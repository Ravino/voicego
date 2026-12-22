package config

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestLoadWithOverlay_RootAndIncludes(t *testing.T) {
	base, _, _ := w0IsolateEnv(t)
	rootPath := filepath.Join(base, "voicego.toml")
	speechPath := filepath.Join(base, "speech.toml")
	outputPath := filepath.Join(base, "output.toml")
	engineCfgPath := filepath.Join(base, "espeak-ng.toml")

	rootText := `[transports.unix]
enabled = true
path = "/tmp/voicego-w0-overlay.sock"

[defaults]
engine = "overeng"
output_module = "null"

[[include.speech]]
path = ` + strconv.Quote(speechPath) + `

[[include.output]]
path = ` + strconv.Quote(outputPath) + `

[[engines.engine]]
name = "overeng"
config = ` + strconv.Quote(engineCfgPath) + `
`
	speechText := "name = \"null\"\noutput_module = \"null\"\npool_size = 1\n"
	outputText := "name = \"null\"\nendpoint = \"null\"\n"
	engineCfgText := "voice = \"en\"\n"
	ov := Overlay{
		rootPath:                 []byte(rootText),
		speechPath:               []byte(speechText),
		outputPath:               []byte(outputText),
		engineCfgPath:            []byte(engineCfgText),
		base + "/unrelated.toml": []byte("ignored = true\n"),
	}

	loaded, err := LoadWithOverlay(t.Context(), rootPath, ov)
	if err != nil {
		t.Fatalf("LoadWithOverlay: %v", err)
	}
	wantRoot := normalizeOverlayPath(rootPath)
	if loaded.RootPath != wantRoot {
		t.Errorf("RootPath = %q, want %q", loaded.RootPath, wantRoot)
	}
	if len(loaded.Engines) != 1 || string(loaded.EngineBytes[0]) != speechText {
		t.Fatalf("speech include from overlay not loaded: len=%d", len(loaded.Engines))
	}
	if len(loaded.Outputs) != 1 || loaded.Outputs[0].EndpointID() != "null" {
		t.Fatalf("output include from overlay not loaded: %+v", loaded.Outputs)
	}
	if string(loaded.OutputBytes[0]) != outputText {
		t.Errorf("OutputBytes = %q, want overlay bytes", loaded.OutputBytes[0])
	}
	if got := string(loaded.EngineConfigBytes["overeng"]); got != engineCfgText {
		t.Errorf("EngineConfigBytes[overeng] = %q, want %q", got, engineCfgText)
	}
	if got := loaded.EngineConfigPaths["overeng"]; got != engineCfgPath {
		t.Errorf("EngineConfigPaths[overeng] = %q, want %q", got, engineCfgPath)
	}

	kinds := map[InputKind]int{}
	for _, in := range loaded.Inputs {
		kinds[in.Kind]++
		if in.Missing {
			t.Errorf("unexpected missing input %+v", in)
		}
	}
	for _, kind := range []InputKind{InputRoot, InputOutput, InputEngineConfig} {
		if kinds[kind] != 1 {
			t.Errorf("input kind %q count = %d, want 1", kind, kinds[kind])
		}
	}
	if d := loaded.Digest(); !strings.HasPrefix(d, "sha256:") || len(d) != len("sha256:")+64 {
		t.Errorf("digest = %q, want sha256:<64 hex>", d)
	}

	// The engine config exists only in the overlay; Validate must accept the
	// supplied bytes without touching disk.
	if err := Validate(t.Context(), loaded, nil, nil, nil); err != nil {
		t.Errorf("Validate(overlay loaded) = %v", err)
	}
}

func TestLoadWithOverlay_FallbackToDiskAndSymlinkKey(t *testing.T) {
	base, _, _ := w0IsolateEnv(t)
	dir := filepath.Join(base, "conf")
	w0Mkdir(t, dir, 0o755)
	rootPath := filepath.Join(dir, "voicego.toml")
	rootText := w0Root("diskeng", w0DropInContent("diskeng", ""))
	w0Write(t, rootPath, rootText, 0o600)

	// An overlay without this root falls back to disk.
	loaded, err := LoadWithOverlay(t.Context(), rootPath, Overlay{
		filepath.Join(base, "other.toml"): []byte("x = 1\n"),
	})
	if err != nil {
		t.Fatalf("LoadWithOverlay fallback: %v", err)
	}
	if len(loaded.Root.Engines.Engine) != 1 || loaded.Root.Engines.Engine[0].Name != "diskeng" {
		t.Fatalf("fallback loaded engines = %+v", loaded.Root.Engines.Engine)
	}
	if loaded.Root.Engines.Engine[0].DropIn {
		t.Error("root engine marked DropIn=true")
	}

	// A symlink to the root resolves to the target for overlay keying; the
	// target's overlay bytes win even though the file exists on disk.
	linkPath := filepath.Join(base, "link.toml")
	if err := os.Symlink(rootPath, linkPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	overlayRoot := w0Root("oveng", w0DropInContent("oveng", ""))
	loaded, err = LoadWithOverlay(t.Context(), linkPath, Overlay{
		rootPath: []byte(overlayRoot),
	})
	if err != nil {
		t.Fatalf("LoadWithOverlay symlink key: %v", err)
	}
	if len(loaded.Root.Engines.Engine) != 1 || loaded.Root.Engines.Engine[0].Name != "oveng" {
		t.Fatalf("symlink-keyed overlay engines = %+v", loaded.Root.Engines.Engine)
	}
	wantResolved := normalizeOverlayPath(rootPath)
	if loaded.RootPath != wantResolved {
		t.Errorf("RootPath = %q, want %q", loaded.RootPath, wantResolved)
	}
	// Provenance records the normalized resolved overlay key.
	if got := loaded.Root.Engines.Engine[0].SourcePath; got != wantResolved {
		t.Errorf("SourcePath = %q, want %q", got, wantResolved)
	}

	// A non-normalized overlay key still matches through normalization.
	unnormalized := filepath.Join(dir, "sub", "..", "voicego.toml")
	loaded, err = LoadWithOverlay(t.Context(), rootPath, Overlay{
		unnormalized: []byte(w0Root("normeng", w0DropInContent("normeng", ""))),
	})
	if err != nil {
		t.Fatalf("LoadWithOverlay unnormalized key: %v", err)
	}
	if len(loaded.Root.Engines.Engine) != 1 || loaded.Root.Engines.Engine[0].Name != "normeng" {
		t.Errorf("unnormalized-key overlay engines = %+v", loaded.Root.Engines.Engine)
	}
}

func TestLoadWithOverlay_ErrorsPreservePathError(t *testing.T) {
	base, _, _ := w0IsolateEnv(t)
	missingRoot := filepath.Join(base, "missing-root.toml")
	_, err := LoadWithOverlay(t.Context(), missingRoot, nil)
	w0WantPathError(t, err)
	if !strings.Contains(err.Error(), "config: read root") {
		t.Errorf("missing root error = %q", err.Error())
	}

	// Missing include with an unrelated overlay also preserves the disk error.
	rootPath := filepath.Join(base, "root.toml")
	missingOut := filepath.Join(base, "missing-out.toml")
	w0Write(t, rootPath, w0Root("eng", w0DropInContent("eng", "")+
		"\n[[include.output]]\npath = "+strconv.Quote(missingOut)+"\n"), 0o600)
	_, err = LoadWithOverlay(t.Context(), rootPath, Overlay{
		filepath.Join(base, "unrelated.toml"): []byte("x = 1\n"),
	})
	w0WantPathError(t, err)
	if !strings.Contains(err.Error(), "config: read output include[0]") {
		t.Errorf("missing output error = %q", err.Error())
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = LoadWithOverlay(ctx, rootPath, nil)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("canceled LoadWithOverlay error = %v, want context.Canceled", err)
	}
}

func TestLoadWithOverlay_EngineConfigValidation(t *testing.T) {
	base, _, _ := w0IsolateEnv(t)
	dir := filepath.Join(base, "conf")
	outPath := filepath.Join(base, "output-null.toml")
	engineCfg := filepath.Join(base, "engine-missing.toml")
	w0Write(t, outPath, "name = \"null\"\nendpoint = \"null\"\n", 0o600)
	rootText := w0Root("miss", w0DropInContent("miss", "config = "+strconv.Quote(engineCfg)+"\n")+
		"\n[[include.output]]\npath = "+strconv.Quote(outPath)+"\n")
	rootPath := filepath.Join(dir, "voicego.toml")
	w0Write(t, rootPath, rootText, 0o600)

	loaded, err := Load(t.Context(), rootPath)
	if err != nil {
		t.Fatalf("Load with missing engine config: %v", err)
	}
	if _, ok := loaded.EngineConfigBytes["miss"]; ok {
		t.Error("missing disk engine config unexpectedly present in EngineConfigBytes")
	}
	// Missing engine config is a digest input with the "missing" marker.
	foundMissing := false
	for _, in := range loaded.Inputs {
		if in.Kind == InputEngineConfig && in.Missing && in.SHA256 == "missing" {
			foundMissing = true
		}
	}
	if !foundMissing {
		t.Errorf("missing engine config not recorded as missing input: %+v", loaded.Inputs)
	}
	var cfgErr *ConfigError
	if err := Validate(t.Context(), loaded, nil, nil, nil); !errors.As(err, &cfgErr) {
		t.Fatalf("Validate without engine config snapshot = %v, want ConfigError", err)
	}

	// Overlay supplies the engine config bytes and satisfies Validate.
	cfgText := "voice = \"en\"\n"
	loaded, err = LoadWithOverlay(t.Context(), rootPath, Overlay{engineCfg: []byte(cfgText)})
	if err != nil {
		t.Fatalf("LoadWithOverlay engine config: %v", err)
	}
	if got := string(loaded.EngineConfigBytes["miss"]); got != cfgText {
		t.Fatalf("EngineConfigBytes[miss] = %q, want %q", got, cfgText)
	}
	if err := Validate(t.Context(), loaded, nil, nil, nil); err != nil {
		t.Errorf("Validate with overlay-only engine config = %v", err)
	}

	// A post-Load path mutation no longer matches the supplied snapshot and
	// falls back to the disk readability check.
	loaded.Root.Engines.Engine[0].Config = filepath.Join(base, "no-such-engine.toml")
	err = Validate(t.Context(), loaded, nil, nil, nil)
	if !errors.As(err, &cfgErr) {
		t.Fatalf("Validate after config path mutation = %v, want ConfigError", err)
	}
	if !strings.Contains(err.Error(), "engines.engine[0].config") {
		t.Errorf("mutation error = %q", err.Error())
	}
}

func TestLoadWithOverlay_PreservesExistingDiskBytesWithoutOverlay(t *testing.T) {
	base, _, _ := w0IsolateEnv(t)
	dir := filepath.Join(base, "conf")
	rootPath := filepath.Join(dir, "voicego.toml")
	rootText := w0Root("eng", w0DropInContent("eng", ""))
	w0Write(t, rootPath, rootText, 0o600)
	wantRoot := normalizeOverlayPath(rootPath)

	disk, err := Load(t.Context(), rootPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	over, err := LoadWithOverlay(t.Context(), rootPath, Overlay{})
	if err != nil {
		t.Fatalf("LoadWithOverlay empty: %v", err)
	}
	if disk.Digest() != over.Digest() {
		t.Errorf("empty overlay digest %q != disk digest %q", over.Digest(), disk.Digest())
	}
	for _, l := range []*Loaded{disk, over} {
		if l.RootPath != wantRoot {
			t.Errorf("RootPath = %q, want %q", l.RootPath, wantRoot)
		}
		if len(l.Inputs) != 1 || l.Inputs[0].Kind != InputRoot {
			t.Errorf("Inputs = %+v, want one root input", l.Inputs)
		}
		if l.Inputs[0].LogicalPath != rootPath {
			t.Errorf("LogicalPath = %q, want %q", l.Inputs[0].LogicalPath, rootPath)
		}
	}
}
