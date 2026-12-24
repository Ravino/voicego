package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestLoadVoiceBundle_Valid(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "en_US-test")
	writeTestBundle(t, dir, defaultTestBundleSpec("en_US-test"))
	b, err := loadVoiceBundle(dir)
	if err != nil {
		t.Fatalf("loadVoiceBundle: %v", err)
	}
	if b.Name != "en_US-test" {
		t.Errorf("Name = %q", b.Name)
	}
	if b.Language != "en-US" {
		t.Errorf("Language = %q, want en-US", b.Language)
	}
	if b.Country != "US" {
		t.Errorf("Country = %q, want US", b.Country)
	}
	if b.SampleRate != 22050 {
		t.Errorf("SampleRate = %d, want 22050", b.SampleRate)
	}
	if b.Sidecar == nil || b.Split == nil {
		t.Fatal("sidecar/split not populated")
	}
	if b.DataDir != filepath.Join(b.BundleDir, "espeak-ng-data") {
		t.Errorf("DataDir = %q", b.DataDir)
	}
	for _, p := range []string{b.EncoderPath, b.DecoderPath, b.TokensPath, b.SidecarPath, b.SplitPath} {
		if !filepath.IsAbs(p) {
			t.Errorf("path %q is not absolute", p)
		}
		if _, err := os.Stat(p); err != nil {
			t.Errorf("missing referenced path %q: %v", p, err)
		}
	}
}

func TestAssetMarkerNamePinned(t *testing.T) {
	// Must match internal/pluginmgr.AssetMarkerName; duplicated here because
	// cmd plugins may not import internal packages.
	if assetMarkerName != ".voicego-asset.json" {
		t.Fatalf("assetMarkerName = %q, want .voicego-asset.json", assetMarkerName)
	}
}

func TestLoadVoiceBundle_ToleratesAssetMarkerAtRoot(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "en_US-test")
	writeTestBundle(t, dir, defaultTestBundleSpec("en_US-test"))
	if err := os.WriteFile(filepath.Join(dir, assetMarkerName), []byte(`{"schema":1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	b, err := loadVoiceBundle(dir)
	if err != nil {
		t.Fatalf("loadVoiceBundle with asset marker: %v", err)
	}
	if b.Name != "en_US-test" {
		t.Errorf("Name = %q, want en_US-test", b.Name)
	}
	bs, err := scanModelsPath(filepath.Dir(dir), quietLogger())
	if err != nil {
		t.Fatalf("scanModelsPath: %v", err)
	}
	c := newCatalog(bs)
	if !c.hasVoice("en_US-test") || !c.hasLanguage("en-US") {
		t.Fatalf("catalog did not advertise voice: voices=%d languages=%+v", len(c.allVoices), c.listLanguages())
	}

	// The marker must not loosen the allowlist for other root entries.
	dir = filepath.Join(t.TempDir(), "en_US-test")
	writeTestBundle(t, dir, defaultTestBundleSpec("en_US-test"))
	for _, name := range []string{assetMarkerName, "unexpected.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := loadVoiceBundle(dir); err == nil {
		t.Fatal("unknown extra root file alongside marker should fail")
	}

	// Marker as a directory is still rejected.
	dir = filepath.Join(t.TempDir(), "en_US-test")
	writeTestBundle(t, dir, defaultTestBundleSpec("en_US-test"))
	if err := os.Mkdir(filepath.Join(dir, assetMarkerName), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := loadVoiceBundle(dir); err == nil {
		t.Fatal("asset marker directory should fail")
	}

	// Marker as a symlink is still rejected.
	dir = filepath.Join(t.TempDir(), "en_US-test")
	writeTestBundle(t, dir, defaultTestBundleSpec("en_US-test"))
	target := filepath.Join(t.TempDir(), "marker.json")
	if err := os.WriteFile(target, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, assetMarkerName)); err != nil {
		t.Fatal(err)
	}
	if _, err := loadVoiceBundle(dir); err == nil {
		t.Fatal("symlinked asset marker should fail")
	}
}

func TestScanModelsPath_RootAndSubdirectories(t *testing.T) {
	// models_path itself is a single bundle.
	root := filepath.Join(t.TempDir(), "single")
	writeTestBundle(t, root, defaultTestBundleSpec("ru_RU-test"))
	bs, err := scanModelsPath(root, quietLogger())
	if err != nil {
		t.Fatalf("scan root: %v", err)
	}
	if len(bs) != 1 || bs[0].Name != "ru_RU-test" {
		t.Fatalf("root scan = %+v", bs)
	}

	// Container directory with two bundles, sorted by name, plus mirror data.
	container := t.TempDir()
	// A stray espeak-ng-data directly under models_path must not be treated as
	// a bundle candidate.
	if err := os.MkdirAll(filepath.Join(container, "espeak-ng-data"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestBundle(t, filepath.Join(container, "zbundle"), defaultTestBundleSpec("en_US-zed"))
	writeTestBundle(t, filepath.Join(container, "abundle"), defaultTestBundleSpec("en_US-amy"))
	// Invalid candidate directories are skipped with a warning.
	if err := os.MkdirAll(filepath.Join(container, "junk"), 0o755); err != nil {
		t.Fatal(err)
	}
	bs, err = scanModelsPath(container, quietLogger())
	if err != nil {
		t.Fatalf("scan container: %v", err)
	}
	if len(bs) != 2 {
		t.Fatalf("container scan len = %d, want 2: %+v", len(bs), bs)
	}
	if bs[0].Name != "en_US-amy" || bs[1].Name != "en_US-zed" {
		t.Fatalf("container scan order = %q, %q", bs[0].Name, bs[1].Name)
	}
}

func TestScanModelsPath_RejectsNonDirectoryAndMissing(t *testing.T) {
	if _, err := scanModelsPath(filepath.Join(t.TempDir(), "nope"), quietLogger()); err == nil {
		t.Fatal("missing models_path should error")
	}
	f := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := scanModelsPath(f, quietLogger()); err == nil {
		t.Fatal("models_path file should error")
	}
	empty := t.TempDir()
	bs, err := scanModelsPath(empty, quietLogger())
	if err != nil {
		t.Fatalf("empty dir scan: %v", err)
	}
	if len(bs) != 0 {
		t.Fatalf("empty dir returned %d bundles", len(bs))
	}
}

func TestLoadVoiceBundle_RejectsMissingOrSymlinkedFiles(t *testing.T) {
	for _, name := range []string{"encoder.onnx", "decoder.onnx", "tokens.txt", "split.json", "espeak-ng-data"} {
		dir := t.TempDir()
		writeTestBundle(t, dir, defaultTestBundleSpec("en_US-test"))
		if err := os.RemoveAll(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
		if _, err := loadVoiceBundle(dir); err == nil {
			t.Errorf("missing %s should fail", name)
		}
	}
	// Symlinked required file is rejected.
	dir := t.TempDir()
	writeTestBundle(t, dir, defaultTestBundleSpec("en_US-test"))
	enc := filepath.Join(dir, "encoder.onnx")
	target := filepath.Join(t.TempDir(), "real-encoder.onnx")
	if err := os.Rename(enc, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, enc); err != nil {
		t.Fatal(err)
	}
	if _, err := loadVoiceBundle(dir); err == nil {
		t.Fatal("symlinked encoder.onnx should fail")
	}

	// espeak-ng-data must carry the four runtime tables.
	dir = t.TempDir()
	writeTestBundle(t, dir, defaultTestBundleSpec("en_US-test"))
	if err := os.Remove(filepath.Join(dir, "espeak-ng-data", "intonations")); err != nil {
		t.Fatal(err)
	}
	if _, err := loadVoiceBundle(dir); err == nil {
		t.Fatal("missing intonations should fail")
	}
}

func TestLoadVoiceBundle_RejectsArchivesAndUnexpectedONNX(t *testing.T) {
	dir := t.TempDir()
	writeTestBundle(t, dir, defaultTestBundleSpec("en_US-test"))
	if err := os.WriteFile(filepath.Join(dir, "bundle.tar.bz2"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadVoiceBundle(dir); err == nil {
		t.Fatal("archive inside bundle should fail")
	}

	dir = t.TempDir()
	writeTestBundle(t, dir, defaultTestBundleSpec("en_US-test"))
	if err := os.WriteFile(filepath.Join(dir, "other.onnx"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadVoiceBundle(dir); err == nil {
		t.Fatal("unexpected .onnx file should fail")
	}

	// Zero or multiple sidecars.
	dir = t.TempDir()
	writeTestBundle(t, dir, defaultTestBundleSpec("en_US-test"))
	if err := os.WriteFile(filepath.Join(dir, "extra.onnx.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadVoiceBundle(dir); err == nil {
		t.Fatal("multiple sidecars should fail")
	}

	// Extra root entries are rejected (fail-closed root layout).
	dir = t.TempDir()
	writeTestBundle(t, dir, defaultTestBundleSpec("en_US-test"))
	if err := os.WriteFile(filepath.Join(dir, "unexpected.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadVoiceBundle(dir); err == nil {
		t.Fatal("extra root file should fail")
	}
	dir = t.TempDir()
	writeTestBundle(t, dir, defaultTestBundleSpec("en_US-test"))
	if err := os.Mkdir(filepath.Join(dir, "extra-dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := loadVoiceBundle(dir); err == nil {
		t.Fatal("extra root directory should fail")
	}

	// Inner symlinks anywhere under espeak-ng-data are rejected.
	dir = t.TempDir()
	writeTestBundle(t, dir, defaultTestBundleSpec("en_US-test"))
	if err := os.Symlink("/etc/passwd", filepath.Join(dir, "espeak-ng-data", "evil")); err != nil {
		t.Fatal(err)
	}
	if _, err := loadVoiceBundle(dir); err == nil {
		t.Fatal("inner espeak-ng-data symlink should fail")
	}
}

func writeSidecar(t *testing.T, dir string, mutate func(map[string]any)) {
	t.Helper()
	sc := map[string]any{
		"audio":          map[string]any{"sample_rate": 22050},
		"espeak":         map[string]any{"voice": "en-us"},
		"inference":      map[string]any{"noise_scale": 0.667, "length_scale": 1.0, "noise_w": 0.8},
		"num_symbols":    len(testPhonemeMapJSON()),
		"language":       map[string]any{"code": "en_US", "region": "US"},
		"phoneme_id_map": testPhonemeMapJSON(),
	}
	mutate(sc)
	writeJSONFile(t, filepath.Join(dir, "en_US-test.onnx.json"), sc)
}

func TestLoadSidecar_Validation(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(map[string]any)
		ok     bool
	}{
		{"valid", func(map[string]any) {}, true},
		{"zero rate", func(m map[string]any) {
			m["audio"] = map[string]any{"sample_rate": 0}
		}, false},
		{"huge rate", func(m map[string]any) {
			m["audio"] = map[string]any{"sample_rate": 384001}
		}, false},
		{"missing espeak voice", func(m map[string]any) {
			m["espeak"] = map[string]any{"voice": " "}
		}, false},
		{"negative noise", func(m map[string]any) {
			m["inference"] = map[string]any{"noise_scale": -0.1, "length_scale": 1, "noise_w": 0.8}
		}, false},
		{"zero length", func(m map[string]any) {
			m["inference"] = map[string]any{"noise_scale": 0.6, "length_scale": 0, "noise_w": 0.8}
		}, false},
		{"negative noise_w", func(m map[string]any) {
			m["inference"] = map[string]any{"noise_scale": 0.6, "length_scale": 1, "noise_w": -1}
		}, false},
		{"empty map", func(m map[string]any) {
			m["phoneme_id_map"] = map[string][]int64{}
		}, false},
		{"multi-rune key", func(m map[string]any) {
			pm := testPhonemeMapJSON()
			pm["ab"] = []int64{99}
			m["phoneme_id_map"] = pm
		}, false},
		{"empty IDs", func(m map[string]any) {
			pm := testPhonemeMapJSON()
			pm["h"] = []int64{}
			m["phoneme_id_map"] = pm
		}, false},
		{"negative ID", func(m map[string]any) {
			pm := testPhonemeMapJSON()
			pm["h"] = []int64{-1}
			m["phoneme_id_map"] = pm
		}, false},
		{"missing BOS", func(m map[string]any) {
			pm := testPhonemeMapJSON()
			delete(pm, "^")
			m["phoneme_id_map"] = pm
		}, false},
		{"missing PAD", func(m map[string]any) {
			pm := testPhonemeMapJSON()
			delete(pm, "_")
			m["phoneme_id_map"] = pm
		}, false},
		{"missing EOS", func(m map[string]any) {
			pm := testPhonemeMapJSON()
			delete(pm, "$")
			m["phoneme_id_map"] = pm
		}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "en_US-test.onnx.json")
			sc := map[string]any{
				"audio":          map[string]any{"sample_rate": 22050},
				"espeak":         map[string]any{"voice": "en-us"},
				"inference":      map[string]any{"noise_scale": 0.667, "length_scale": 1.0, "noise_w": 0.8},
				"num_symbols":    len(testPhonemeMapJSON()),
				"language":       map[string]any{"code": "en_US", "region": "US"},
				"phoneme_id_map": testPhonemeMapJSON(),
			}
			c.mutate(sc)
			writeJSONFile(t, path, sc)
			_, err := loadSidecar(path)
			if (err == nil) != c.ok {
				t.Fatalf("loadSidecar err = %v, want ok=%v", err, c.ok)
			}
		})
	}
	// Not JSON at all.
	path := filepath.Join(t.TempDir(), "bad.onnx.json")
	if err := os.WriteFile(path, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadSidecar(path); err == nil {
		t.Fatal("malformed JSON sidecar should fail")
	}
}

func TestValidateTokens(t *testing.T) {
	baseMap := testPhonemeMapJSON()
	write := func(t *testing.T, content string) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "tokens.txt")
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	good := "_ 0\n^ 1\n$ 2\n  3\nh 4\nə 5\nl 6\no 7\n, 8\n. 9\nc 10\n"
	if err := validateTokens(write(t, good), baseMap); err != nil {
		t.Fatalf("valid tokens: %v", err)
	}
	// CRLF and blank lines are tolerated.
	if err := validateTokens(write(t, strings.ReplaceAll(good, "\n", "\r\n")+"\r\n"), baseMap); err != nil {
		t.Fatalf("CRLF tokens: %v", err)
	}
	badCases := map[string]string{
		"malformed line": "_ 0\nno-space\n",
		"bad id":         "_ 0\n^ 1\n$ 2\n  3\nh x\n",
		"duplicate":      "_ 0\n^ 1\n$ 2\n  3\nh 4\nh 5\n",
		"count mismatch": "_ 0\n^ 1\n$ 2\n",
		"disagreeing ID": "_ 0\n^ 1\n$ 2\n  3\nh 99\nə 5\nl 6\no 7\n, 8\n. 9\nc 10\n",
		"missing symbol": "_ 0\n^ 1\n$ 2\n  3\nə 5\nl 6\no 7\n, 8\n. 9\nc 10\n",
		"extra symbol":   good + "z 11\n",
	}
	for name, content := range badCases {
		if err := validateTokens(write(t, content), baseMap); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
	if err := validateTokens(filepath.Join(t.TempDir(), "missing"), baseMap); err == nil {
		t.Error("missing tokens.txt: want error")
	}
}

func TestLoadSplitManifest_Validation(t *testing.T) {
	makeDir := func(t *testing.T) (string, map[string]any) {
		t.Helper()
		dir := t.TempDir()
		writeTestBundle(t, dir, defaultTestBundleSpec("en_US-test"))
		raw, err := os.ReadFile(filepath.Join(dir, "split.json"))
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		return dir, m
	}
	writeSplit := func(t *testing.T, dir string, m map[string]any) {
		t.Helper()
		writeJSONFile(t, filepath.Join(dir, "split.json"), m)
	}

	cases := []struct {
		name   string
		mutate func(m map[string]any)
	}{
		{"schema version", func(m map[string]any) { m["schema_version"] = 2 }},
		{"splitter name", func(m map[string]any) {
			m["splitter"] = map[string]any{"name": "other", "version": "1.0.0"}
		}},
		{"splitter empty version", func(m map[string]any) {
			m["splitter"] = map[string]any{"name": "piper-streaming-splitter", "version": ""}
		}},
		{"source sha invalid", func(m map[string]any) {
			m["source"] = map[string]any{"voice": "en_US-test", "onnx": map[string]any{"sha256": "short"}}
		}},
		{"source voice mismatch", func(m map[string]any) {
			m["source"] = map[string]any{"voice": "xx_XX-other", "onnx": map[string]any{"sha256": strings.Repeat("a", 64)}}
		}},
		{"encoder file name", func(m map[string]any) {
			a := m["assets"].(map[string]any)
			a["encoder"] = map[string]any{"file": "enc.onnx", "sha256": strings.Repeat("a", 64), "size": 1}
		}},
		{"encoder size mismatch", func(m map[string]any) {
			a := m["assets"].(map[string]any)
			e := a["encoder"].(map[string]any)
			e["size"] = 999999
		}},
		{"encoder sha mismatch", func(m map[string]any) {
			a := m["assets"].(map[string]any)
			e := a["encoder"].(map[string]any)
			e["sha256"] = strings.Repeat("b", 64)
		}},
		{"decoder sha invalid", func(m map[string]any) {
			a := m["assets"].(map[string]any)
			d := a["decoder"].(map[string]any)
			d["sha256"] = "xyz"
		}},
		{"latent name", func(m map[string]any) {
			m["model"].(map[string]any)["latent_name"] = "latent"
		}},
		{"hop length", func(m map[string]any) {
			m["model"].(map[string]any)["hop_length"] = 512
		}},
		{"frame rate mismatch", func(m map[string]any) {
			m["model"].(map[string]any)["frame_rate_hz"] = 99.0
		}},
		{"context zero", func(m map[string]any) {
			m["streaming"].(map[string]any)["context_frames"] = 0
		}},
		{"context too large", func(m map[string]any) {
			m["streaming"].(map[string]any)["context_frames"] = 13
		}},
		{"required context invalid", func(m map[string]any) {
			m["streaming"].(map[string]any)["context_frames_required"] = 13
		}},
		{"qualification pending", func(m map[string]any) {
			m["qualification"] = map[string]any{"status": "pending", "checks": map[string]any{"ok": map[string]any{"pass": true}}}
		}},
		{"qualification fail", func(m map[string]any) {
			m["qualification"] = map[string]any{"status": "fail"}
		}},
		{"qualification unknown", func(m map[string]any) {
			m["qualification"] = map[string]any{"status": "maybe"}
		}},
		{"pass without probe", func(m map[string]any) {
			m["streaming"].(map[string]any)["context_probe"] = nil
		}},
		{"pass empty probe", func(m map[string]any) {
			m["streaming"].(map[string]any)["context_probe"] = []any{}
		}},
		{"pass malformed probe", func(m map[string]any) {
			m["streaming"].(map[string]any)["context_probe"] = map[string]any{"ok": true}
		}},
		{"pass probe missing key", func(m map[string]any) {
			m["streaming"].(map[string]any)["context_probe"] = []any{map[string]any{"context_frames": 12}}
		}},
		{"pass probe non-integer context_frames", func(m map[string]any) {
			m["streaming"].(map[string]any)["context_probe"] = []any{map[string]any{
				"context_frames": 12.5, "max_abs_diff": 0.0, "rms_diff": 0.0, "drift_samples": 0,
			}}
		}},
		{"pass probe null numeric", func(m map[string]any) {
			m["streaming"].(map[string]any)["context_probe"] = []any{map[string]any{
				"context_frames": 12, "max_abs_diff": nil, "rms_diff": 0.0, "drift_samples": 0,
			}}
		}},
		{"pass missing required context", func(m map[string]any) {
			delete(m["streaming"].(map[string]any), "context_frames_required")
		}},
		{"pass null required context", func(m map[string]any) {
			m["streaming"].(map[string]any)["context_frames_required"] = nil
		}},
		{"pass without checks", func(m map[string]any) {
			m["qualification"] = map[string]any{"status": "pass", "checks": nil, "failed": []any{}}
		}},
		{"pass empty checks", func(m map[string]any) {
			m["qualification"] = map[string]any{"status": "pass", "checks": map[string]any{}, "failed": []any{}}
		}},
		{"pass scalar checks", func(m map[string]any) {
			m["qualification"] = map[string]any{"status": "pass", "checks": map[string]any{"ok": true}, "failed": []any{}}
		}},
		{"pass missing required check", func(m map[string]any) {
			checks := testQualificationChecks()
			delete(checks, "receptive_field")
			m["qualification"] = map[string]any{"status": "pass", "checks": checks, "failed": []any{}}
		}},
		{"pass missing pass field", func(m map[string]any) {
			checks := testQualificationChecks()
			delete(checks["roundtrip"].(map[string]any), "pass")
			m["qualification"] = map[string]any{"status": "pass", "checks": checks, "failed": []any{}}
		}},
		{"pass false check", func(m map[string]any) {
			checks := testQualificationChecks()
			checks["roundtrip"].(map[string]any)["pass"] = false
			m["qualification"] = map[string]any{"status": "pass", "checks": checks, "failed": []any{}}
		}},
		{"pass string pass field", func(m map[string]any) {
			checks := testQualificationChecks()
			checks["roundtrip"].(map[string]any)["pass"] = "true"
			m["qualification"] = map[string]any{"status": "pass", "checks": checks, "failed": []any{}}
		}},
		{"pass missing failed", func(m map[string]any) {
			m["qualification"] = map[string]any{"status": "pass", "checks": testQualificationChecks()}
		}},
		{"pass null failed", func(m map[string]any) {
			m["qualification"] = map[string]any{"status": "pass", "checks": testQualificationChecks(), "failed": nil}
		}},
		{"pass failed list", func(m map[string]any) {
			m["qualification"] = map[string]any{"status": "pass", "checks": testQualificationChecks(), "failed": []any{"roundtrip"}}
		}},
		{"pass failed scalar", func(m map[string]any) {
			m["qualification"] = map[string]any{"status": "pass", "checks": testQualificationChecks(), "failed": "ok"}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir, m := makeDir(t)
			c.mutate(m)
			writeSplit(t, dir, m)
			if _, err := loadSplitManifest(filepath.Join(dir, "split.json"), dir, "en_US-test"); err == nil {
				t.Fatalf("loadSplitManifest should fail")
			}
		})
	}

	// Qualified "pass" with probe, all six ADR checks passing and an empty
	// failed array is accepted.
	dir, m := makeDir(t)
	m["qualification"] = map[string]any{
		"status": "pass",
		"checks": testQualificationChecks(),
		"failed": []any{},
	}
	writeSplit(t, dir, m)
	s, err := loadSplitManifest(filepath.Join(dir, "split.json"), dir, "en_US-test")
	if err != nil {
		t.Fatalf("pass bundle rejected: %v", err)
	}
	if s.Qualification.Status != "pass" {
		t.Fatalf("status = %q", s.Qualification.Status)
	}
}

func TestLoadVoiceBundle_SampleRateAgreement(t *testing.T) {
	dir := t.TempDir()
	spec := defaultTestBundleSpec("en_US-test")
	spec.sampleRate = 16000 // sidecar and split both 16000 initially
	writeTestBundle(t, dir, spec)
	// Keep split at 22050 but sidecar at 16000.
	raw, err := os.ReadFile(filepath.Join(dir, "split.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m["model"].(map[string]any)["sample_rate"] = 22050
	m["model"].(map[string]any)["frame_rate_hz"] = 22050.0 / float64(hopLength)
	writeJSONFile(t, filepath.Join(dir, "split.json"), m)
	// Also update sidecar audio rate to 22050 so agreement holds; then break it.
	writeSidecar(t, dir, func(sc map[string]any) {
		sc["audio"] = map[string]any{"sample_rate": 16000}
	})
	if _, err := loadVoiceBundle(dir); err == nil {
		t.Fatal("sample rate disagreement should fail")
	}
}

func TestNewCatalog_LanguageAndVoiceLookup(t *testing.T) {
	mk := func(voice, lang, country string, rate uint32) voiceBundle {
		sc := &modelSidecar{}
		return voiceBundle{Name: voice, Language: lang, Country: country, SampleRate: rate, Sidecar: sc}
	}
	c := newCatalog([]voiceBundle{
		mk("ru_RU-one", "ru_RU", "RU", 22050),
		mk("en_US-one", "en_US", "US", 16000),
		mk("ru_RU-two", "ru_RU", "RU", 22050),
	})
	if got := c.listLanguages(); len(got) != 2 || got[0].GetCode() != "en-US" || got[1].GetCode() != "ru-RU" {
		t.Fatalf("languages = %+v", got)
	}
	if got := c.listVoices(""); len(got) != 3 {
		t.Fatalf("all voices = %d, want 3", len(got))
	}
	if got := c.listVoices("ru_RU"); len(got) != 2 {
		t.Fatalf("ru voices = %d, want 2", len(got))
	}
	if got := c.listVoices("ru"); len(got) != 0 {
		t.Fatalf("exact ru filter = %d, want 0", len(got))
	}
	if !c.hasLanguage("ru-RU") || !c.hasLanguage("ru_RU") || c.hasLanguage("de") {
		t.Fatal("hasLanguage mismatch")
	}
	if !c.hasVoice("ru_RU-one") || c.hasVoice("nope") {
		t.Fatal("hasVoice mismatch")
	}
	b := c.bundleFor("en_US-one")
	if b == nil || b.SampleRate != 16000 {
		t.Fatalf("bundleFor = %+v", b)
	}
	if c.bundleFor("nope") != nil || (*catalog)(nil).hasVoice("x") || (*catalog)(nil).listVoices("") != nil {
		t.Fatal("nil catalog methods mismatch")
	}
}

func TestWireLanguageAndFallback(t *testing.T) {
	sc := &modelSidecar{}
	sc.Language.Code = "ru_RU"
	sc.Language.Region = "RU"
	lang, region := wireLanguage(sc)
	if lang != "ru-RU" || region != "RU" {
		t.Fatalf("wireLanguage = %q, %q", lang, region)
	}
	sc.Language.Code = ""
	sc.Language.Family = "de"
	lang, _ = wireLanguage(sc)
	if lang != "de" {
		t.Fatalf("family fallback = %q", lang)
	}
	cases := map[string]string{
		"en_US-amy":        "en-US",
		"ru_RU-irina":      "ru-RU",
		"noseparator":      "",
		"longprefix-voice": "",
		"en-voice":         "en",
	}
	for in, want := range cases {
		if got := langFromVoiceName(in); got != want {
			t.Errorf("langFromVoiceName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestResolveModelsPath(t *testing.T) {
	dir := t.TempDir()
	if got := resolveModelsPath(dir); got != dir {
		t.Fatalf("resolve existing = %q, want %q", got, dir)
	}
	if got := resolveModelsPath(filepath.Join(dir, "missing")); got != "" {
		t.Fatalf("resolve missing = %q, want empty", got)
	}
	if got := resolveModelsPath(""); got != "" && !strings.Contains(got, "models-streaming") {
		t.Fatalf("resolve default = %q", got)
	}
}

func TestIsHex64AndSaneFloatHelpers(t *testing.T) {
	if !isHex64(strings.Repeat("a", 64)) || !isHex64(strings.Repeat("0", 64)) {
		t.Fatal("valid hex rejected")
	}
	for _, bad := range []string{"", strings.Repeat("a", 63), strings.Repeat("a", 65), strings.Repeat("A", 64), strings.Repeat("g", 64)} {
		if isHex64(bad) {
			t.Errorf("isHex64(%q) = true, want false", bad)
		}
	}
}

func TestModelSidecarInferenceRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "x.onnx.json")
	writeJSONFile(t, path, map[string]any{
		"audio":          map[string]any{"sample_rate": 22050, "quality": "medium"},
		"espeak":         map[string]any{"voice": "ru"},
		"inference":      map[string]any{"noise_scale": 0.667, "length_scale": 1.0, "noise_w": 0.8},
		"phoneme_id_map": testPhonemeMapJSON(),
		"language":       map[string]any{"code": "ru_RU", "region": "RU"},
	})
	sc, err := loadSidecar(path)
	if err != nil {
		t.Fatalf("loadSidecar: %v", err)
	}
	if sc.Audio.Quality != "medium" || sc.Espeak.Voice != "ru" {
		t.Errorf("sidecar fields = %+v", sc)
	}
	if !reflect.DeepEqual(sc.PhonemeIDMap, testPhonemeMapJSON()) {
		t.Errorf("map roundtrip mismatch")
	}
}
