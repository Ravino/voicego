package config

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

// writeRoot renders root-minimal.toml with the placeholder include paths
// replaced by the absolute paths to actual fixture files, returning the
// path to the rendered root in the test's TempDir.
//
// Tests that need to break a specific check pass a transform to mutate the
// rendered text before it lands on disk.
func writeRoot(t *testing.T, enginePath, outputPath string, transforms ...func(string) string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "root-minimal.toml"))
	if err != nil {
		t.Fatalf("read root template: %v", err)
	}
	text := string(raw)
	text = strings.ReplaceAll(text, "ENGINE_NULL_PATH", enginePath)
	text = strings.ReplaceAll(text, "OUTPUT_NULL_PATH", outputPath)
	for _, tr := range transforms {
		text = tr(text)
	}
	dst := filepath.Join(t.TempDir(), "voicego.toml")
	if err := os.WriteFile(dst, []byte(text), 0o600); err != nil {
		t.Fatalf("write root: %v", err)
	}
	return dst
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("abs %s: %v", name, err)
	}
	return p
}

func TestLoad_RoundTripMinimal(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1000")
	enginePath := fixture(t, "engine-null.toml")
	outputPath := fixture(t, "output-null.toml")
	root := writeRoot(t, enginePath, outputPath)

	loaded, err := Load(t.Context(), root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded == nil {
		t.Fatal("Load returned nil")
	}

	// Server section: socket env-expanded.
	if got, want := loaded.Root.Server.Socket, "/run/user/1000/voicego.sock"; got != want {
		t.Errorf("Server.Socket = %q, want %q", got, want)
	}
	if loaded.Root.Server.LogLevel != "info" {
		t.Errorf("Server.LogLevel = %q", loaded.Root.Server.LogLevel)
	}
	if loaded.Root.Server.QueueSize != 64 {
		t.Errorf("Server.QueueSize = %d", loaded.Root.Server.QueueSize)
	}

	// Defaults section.
	if loaded.Root.Defaults.Engine != "null" {
		t.Errorf("Defaults.Engine = %q", loaded.Root.Defaults.Engine)
	}
	if loaded.Root.Defaults.OutputModule != "null" {
		t.Errorf("Defaults.OutputModule = %q", loaded.Root.Defaults.OutputModule)
	}
	if loaded.Root.Defaults.Language != "und" {
		t.Errorf("Defaults.Language = %q", loaded.Root.Defaults.Language)
	}
	if loaded.Root.Defaults.Voice != "null" {
		t.Errorf("Defaults.Voice = %q", loaded.Root.Defaults.Voice)
	}

	// Include paths got env-expanded (no $ remains, paths point at fixtures).
	if got := loaded.Root.Include.Speech[0].Path; got != enginePath {
		t.Errorf("Include.Speech[0].Path = %q, want %q", got, enginePath)
	}
	if got := loaded.Root.Include.Output[0].Path; got != outputPath {
		t.Errorf("Include.Output[0].Path = %q, want %q", got, outputPath)
	}

	// Engine parsed.
	if len(loaded.Engines) != 1 {
		t.Fatalf("len(Engines) = %d", len(loaded.Engines))
	}
	if loaded.Engines[0].Name != "null" {
		t.Errorf("Engines[0].Name = %q", loaded.Engines[0].Name)
	}
	if loaded.Engines[0].Params.Bounds.Rate.Max != 100 {
		t.Errorf("Engines[0].Params.Bounds.Rate.Max = %d", loaded.Engines[0].Params.Bounds.Rate.Max)
	}
	if len(loaded.Engines[0].Voices) != 1 || loaded.Engines[0].Voices[0].Name != "null" {
		t.Errorf("Engines[0].Voices = %+v", loaded.Engines[0].Voices)
	}

	// Engine raw bytes stashed for later factory re-decode.
	if len(loaded.EngineBytes) != 1 {
		t.Fatalf("len(EngineBytes) = %d", len(loaded.EngineBytes))
	}
	if len(loaded.EngineBytes[0]) == 0 {
		t.Error("EngineBytes[0] is empty")
	}
	// Sanity: feed the bytes back through BurntSushi and confirm we recover
	// the same name. This is the contract Phase 2 engine factories rely on.
	var roundtrip Engine
	if _, err := toml.Decode(string(loaded.EngineBytes[0]), &roundtrip); err != nil {
		t.Fatalf("round-trip engine decode: %v", err)
	}
	if roundtrip.Name != "null" {
		t.Errorf("round-trip Engine.Name = %q", roundtrip.Name)
	}

	// Output parsed + raw bytes stashed.
	if len(loaded.Outputs) != 1 || loaded.Outputs[0].Name != "null" {
		t.Errorf("Outputs = %+v", loaded.Outputs)
	}
	if len(loaded.OutputBytes) != 1 || len(loaded.OutputBytes[0]) == 0 {
		t.Errorf("OutputBytes empty")
	}
}

func TestLoad_EnvExpansionSocket(t *testing.T) {
	tests := []struct {
		name   string
		setenv string
		want   string
	}{
		{name: "literal", setenv: "/run/user/1000", want: "/run/user/1000/voicego.sock"},
		{name: "other-uid", setenv: "/run/user/2000", want: "/run/user/2000/voicego.sock"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_RUNTIME_DIR", tc.setenv)
			enginePath := fixture(t, "engine-null.toml")
			outputPath := fixture(t, "output-null.toml")
			root := writeRoot(t, enginePath, outputPath)
			loaded, err := Load(t.Context(), root)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got := loaded.Root.Server.Socket; got != tc.want {
				t.Errorf("Server.Socket = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLoad_EnvExpansionExtra(t *testing.T) {
	t.Setenv("HOME", "/home/example")
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1000")

	enginePath := fixture(t, "engine-null-with-extra.toml")
	outputPath := fixture(t, "output-null.toml")
	root := writeRoot(t, enginePath, outputPath)

	loaded, err := Load(t.Context(), root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	extra := loaded.Engines[0].Extra
	if extra == nil {
		t.Fatal("Engines[0].Extra is nil")
	}
	if got, want := extra["path_voices"], "/home/example/voices"; got != want {
		t.Errorf("path_voices = %v, want %q", got, want)
	}
	if got, want := extra["data_path"], "/home/example/data"; got != want {
		t.Errorf("data_path = %v, want %q", got, want)
	}
	// leftover_string is NOT in the path_/_path family; it must stay verbatim.
	if got, want := extra["leftover_string"], "$HOME/never_expanded"; got != want {
		t.Errorf("leftover_string = %v, want %q (must not be expanded)", got, want)
	}
	// Schema keys were stripped from Extra (so factories see only their
	// own opaque options).
	for _, k := range []string{"name", "output_module", "pool_size", "params", "voices"} {
		if _, present := extra[k]; present {
			t.Errorf("Extra still contains schema key %q", k)
		}
	}
}

func TestLoad_MissingRootFile(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist.toml")
	_, err := Load(t.Context(), missing)
	if err == nil {
		t.Fatal("Load(missing) returned nil error")
	}
	var pathErr *fs.PathError
	if !errors.As(err, &pathErr) {
		t.Errorf("errors.As(*fs.PathError) failed; err = %v", err)
	}
}

func TestLoad_MalformedRoot(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("testdata", "root-malformed.toml"))
	if err != nil {
		t.Fatalf("read malformed fixture: %v", err)
	}
	dst := filepath.Join(t.TempDir(), "voicego.toml")
	if err := os.WriteFile(dst, src, 0o600); err != nil {
		t.Fatalf("write malformed: %v", err)
	}
	_, err = Load(t.Context(), dst)
	if err == nil {
		t.Fatal("Load(malformed) returned nil error")
	}
	if !strings.Contains(err.Error(), "parse root") {
		t.Errorf("expected wrapped parse error; got %v", err)
	}
}

func TestLoad_MissingIncludePath(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1000")
	bogusEngine := filepath.Join(t.TempDir(), "no-such-engine.toml")
	outputPath := fixture(t, "output-null.toml")
	root := writeRoot(t, bogusEngine, outputPath)

	_, err := Load(t.Context(), root)
	if err == nil {
		t.Fatal("expected error for missing include path")
	}
	var pathErr *fs.PathError
	if !errors.As(err, &pathErr) {
		t.Errorf("errors.As(*fs.PathError) failed; err = %v", err)
	}
}

func TestLoad_CancelledContext(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1000")
	enginePath := fixture(t, "engine-null.toml")
	outputPath := fixture(t, "output-null.toml")
	root := writeRoot(t, enginePath, outputPath)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := Load(ctx, root)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Load with cancelled ctx: err = %v, want context.Canceled", err)
	}
}

// TestLoad_ShippedFullFleetSample loads the operator-target voicego.toml.example
// using a copy whose [[include.output]] path is rewritten to a local fixture
// (the operator-target path /etc/voicego/outputs/alsa.toml is fine on a deployed
// system but doesn't exist in CI). The point of the test is to confirm the
// shipped core-only sample (espeak-ng only; classic espeak, rhvoice and piper
// are commented optional examples) round-trips through Load, and that appending
// the optional out-of-core stanzas still parses.
func TestLoad_ShippedFullFleetSample(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1000")
	src, err := os.ReadFile("../../configs/voicego.toml.example")
	if err != nil {
		t.Fatalf("read sample: %v", err)
	}
	outputPath := fixture(t, "output-null.toml")
	baseText := strings.ReplaceAll(string(src), "/etc/voicego/outputs/alsa.toml", outputPath)

	writeSample := func(t *testing.T, text string) string {
		t.Helper()
		dst := filepath.Join(t.TempDir(), "voicego.toml")
		if err := os.WriteFile(dst, []byte(text), 0o600); err != nil {
			t.Fatalf("write sample: %v", err)
		}
		return dst
	}

	t.Run("shipped core-only sample", func(t *testing.T) {
		loaded, err := Load(t.Context(), writeSample(t, baseText))
		if err != nil {
			t.Fatalf("Load sample: %v", err)
		}
		if got, want := len(loaded.Root.Engines.Engine), 1; got != want {
			t.Fatalf("engines = %d, want %d", got, want)
		}
		wantNames := []string{"espeak-ng"}
		for i, e := range loaded.Root.Engines.Engine {
			if e.Name != wantNames[i] {
				t.Errorf("engine[%d].name = %q, want %q", i, e.Name, wantNames[i])
			}
		}
		if loaded.Root.Defaults.Engine != "espeak-ng" {
			t.Errorf("defaults.engine = %q, want \"espeak-ng\"", loaded.Root.Defaults.Engine)
		}
		if loaded.Root.Defaults.OutputModule != "alsa" {
			t.Errorf("defaults.output_module = %q, want \"alsa\"", loaded.Root.Defaults.OutputModule)
		}
		// Commented optional classic espeak/rhvoice/piper examples must not be loaded.
		if !loaded.Root.Engines.Engine[0].Enabled {
			t.Errorf("espeak-ng should be enabled=true; got false")
		}
		if loaded.Root.Engines.Engine[0].Load != "eager" {
			t.Errorf("espeak-ng load = %q, want \"eager\"", loaded.Root.Engines.Engine[0].Load)
		}
	})

	t.Run("optional plugin stanzas parse when appended", func(t *testing.T) {
		text := baseText + `
[[engines.engine]]
name     = "espeak"
enabled  = false
load     = "eager"
config   = "$HOME/.config/voicego/engines/espeak.toml"

[[engines.engine]]
name     = "rhvoice"
enabled  = true
load     = "eager"
config   = "$HOME/.config/voicego/engines/rhvoice.toml"
validate = "strict"

[[engines.engine]]
name     = "piper"
enabled  = true
load     = "lazy"
config   = "$HOME/.config/voicego/engines/piper.toml"
`
		loaded, err := Load(t.Context(), writeSample(t, text))
		if err != nil {
			t.Fatalf("Load sample with optional stanzas: %v", err)
		}
		if got, want := len(loaded.Root.Engines.Engine), 4; got != want {
			t.Fatalf("engines = %d, want %d", got, want)
		}
		wantNames := []string{"espeak-ng", "espeak", "rhvoice", "piper"}
		for i, e := range loaded.Root.Engines.Engine {
			if e.Name != wantNames[i] {
				t.Errorf("engine[%d].name = %q, want %q", i, e.Name, wantNames[i])
			}
		}
		espeak := loaded.Root.Engines.Engine[1]
		if espeak.Enabled || !espeak.EnabledSet || espeak.Load != "eager" {
			t.Errorf("classic espeak = %+v, want disabled explicit eager", espeak)
		}
		rhvoice := loaded.Root.Engines.Engine[2]
		if !rhvoice.Enabled || !rhvoice.EnabledSet || rhvoice.Validate != "strict" {
			t.Errorf("rhvoice = %+v, want enabled strict", rhvoice)
		}
		piper := loaded.Root.Engines.Engine[3]
		if piper.Load != "lazy" || !piper.Enabled {
			t.Errorf("piper = %+v, want enabled lazy", piper)
		}
	})
}

// TestLoad_RejectsUnknownRootKey asserts strict root-schema decoding: an
// unknown key in voicego.toml fails Load instead of being silently ignored.
func TestLoad_RejectsUnknownRootKey(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1000")
	enginePath := fixture(t, "engine-null.toml")
	outputPath := fixture(t, "output-null.toml")

	cases := []struct {
		name    string
		edit    func(string) string
		wantKey string
	}{
		{
			name: "typo in server table",
			edit: func(s string) string {
				return strings.Replace(s, "[server]\n", "[server]\nmax_connection = 5\n", 1)
			},
			wantKey: "max_connection",
		},
		{
			name:    "unknown top-level table",
			edit:    func(s string) string { return s + "\n[bogus]\nx = 1\n" },
			wantKey: "bogus",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := writeRoot(t, enginePath, outputPath, tc.edit)
			_, err := Load(t.Context(), root)
			if err == nil {
				t.Fatalf("Load accepted unknown root key %q", tc.wantKey)
			}
			if !strings.Contains(err.Error(), tc.wantKey) {
				t.Errorf("Load error %q does not name unknown key %q", err, tc.wantKey)
			}
		})
	}
}
