package schema_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"

	"voicego/internal/config"
	"voicego/internal/lint"
	enginehost "voicego/internal/plugin"
	"voicego/internal/pluginmgr"
)

// TestCoreEspeakNGMetadata verifies the packaged core engine metadata
// (packaging/metadata/espeak-ng/plugin.json): schema 1, host metadata lookup
// acceptance, release/cutover fields, and config_schema coverage of every key
// in the shipped espeak-ng config templates (active and commented defaults).
func TestCoreEspeakNGMetadata(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	metaDir := filepath.Join(repoRoot, "packaging", "metadata")
	metaPath := filepath.Join(metaDir, "espeak-ng", "plugin.json")
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatalf("read %s: %v", metaPath, err)
	}

	// Full plugin.json schema 1 JSON parse (the core metadata is not an archive
	// bundle, so it carries no files table; ValidateManifest is bundle-only).
	manifest, err := pluginmgr.ParseManifest(raw)
	if err != nil {
		t.Fatalf("ParseManifest(%s): %v", metaPath, err)
	}
	if manifest.Engine != "espeak-ng" {
		t.Errorf("engine = %q, want espeak-ng", manifest.Engine)
	}
	if _, err := pluginmgr.ParseSemVer(manifest.PluginVersion); err != nil {
		t.Errorf("plugin_version %q: %v", manifest.PluginVersion, err)
	}
	if manifest.Source == nil || strings.TrimSpace(manifest.Source.URL) == "" {
		t.Errorf("source.url must record provenance")
	}
	if manifest.EngineDefaults == nil || manifest.EngineDefaults.Load != "eager" {
		t.Errorf("engine_defaults.load = %+v, want eager", manifest.EngineDefaults)
	}
	if manifest.Compatibility == nil || manifest.Compatibility.EngineProtocol == nil {
		t.Fatalf("compatibility.engine_protocol missing")
	}
	if manifest.Compatibility.EngineProtocol.Major != 1 || manifest.Compatibility.EngineProtocol.MinMinor > pluginmgr.ManifestHostMinor {
		t.Errorf("compatibility.engine_protocol = %+v incompatible with host %d.%d",
			manifest.Compatibility.EngineProtocol, pluginmgr.ManifestHostMajor, pluginmgr.ManifestHostMinor)
	}
	if _, err := pluginmgr.ParseSemVer(manifest.Compatibility.MinVoicego); err != nil {
		t.Errorf("compatibility.min_voicego %q: %v", manifest.Compatibility.MinVoicego, err)
	}
	if manifest.Voices == nil || manifest.Voices.Mode != "dynamic" {
		t.Errorf("voices = %+v, want mode dynamic", manifest.Voices)
	}
	if manifest.ConfigSchema == nil || manifest.ConfigSchema.Schema != 1 {
		t.Fatalf("config_schema must be present with schema 1")
	}

	// Host metadata lookup (state/data homes are empty temp dirs; core dir
	// points at the packaging metadata tree).
	res, err := (enginehost.ManifestLookupOptions{
		StateHome: t.TempDir(),
		DataHome:  t.TempDir(),
		CoreDirs:  []string{metaDir},
	}).Lookup("espeak-ng")
	if err != nil {
		t.Fatalf("host manifest lookup: %v", err)
	}
	if res.Location.Source != enginehost.ManifestSourceCore {
		t.Errorf("lookup source = %q, want core", res.Location.Source)
	}
	if res.Manifest.ConfigSchema == nil {
		t.Fatalf("lookup returned no config_schema")
	}

	// Every declared schema field must be well formed and every shipped config
	// template key (active or commented) must be described by the schema.
	schemaKeys := make(map[string]bool, len(res.Manifest.ConfigSchema.Fields))
	for i, f := range res.Manifest.ConfigSchema.Fields {
		if f.Key == "" {
			t.Errorf("config_schema.fields[%d] has empty key", i)
		}
		if schemaKeys[f.Key] {
			t.Errorf("config_schema.fields[%d] duplicate key %q", i, f.Key)
		}
		schemaKeys[f.Key] = true
		if len(f.Default) > 0 && !json.Valid(f.Default) {
			t.Errorf("config_schema field %q has invalid default JSON %s", f.Key, f.Default)
		}
	}

	commentKeyRE := regexp.MustCompile(`^#\s*([a-z_][a-z0-9_]*)\s*=`)
	for _, rel := range []string{
		"configs/engines/espeak-ng.toml",
		"configs/release/engines/espeak-ng.toml",
	} {
		path := filepath.Join(repoRoot, rel)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		var doc map[string]any
		if _, err := toml.Decode(string(data), &doc); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		if _, ok := doc["voice_data_path"]; ok {
			t.Errorf("%s must omit active voice_data_path so catalog seed applies", rel)
		}
		for key := range doc {
			if !schemaKeys[key] {
				t.Errorf("%s key %q is missing from core plugin.json config_schema", rel, key)
			}
		}
		for _, line := range strings.Split(string(data), "\n") {
			if m := commentKeyRE.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
				if !schemaKeys[m[1]] {
					t.Errorf("%s commented key %q is missing from core plugin.json config_schema", rel, m[1])
				}
			}
		}
		diags := lint.ValidateEngineConfigWithEnums("espeak-ng", data, res.Manifest.ConfigSchema, nil)
		for _, d := range diags {
			if d.Severity == lint.SeverityError {
				t.Errorf("%s failed schema validation at %q: %s", rel, d.Path, d.Message)
			}
		}
	}
}

// classicEspeakConfigSchema mirrors the schema emitted by
// scripts/plugin_catalog_metadata.py (config_schema("espeak")) and the
// cmd/voicego-engine-espeak Config struct. It is the schema shipped in the
// classic espeak catalog bundle manifest; the template shipped in the bundle
// and configs/engines/espeak.toml must cover exactly these keys.
func classicEspeakConfigSchema() *enginehost.PluginConfigSchema {
	raw := func(s string) json.RawMessage { return json.RawMessage(s) }
	return &enginehost.PluginConfigSchema{
		Schema: 1,
		Fields: []enginehost.PluginConfigField{
			{Key: "voice_data_path", Type: "path", Default: raw(`""`)},
			{Key: "default_voice", Type: "string", Default: raw(`"default"`)},
			{Key: "default_language", Type: "string", Default: raw(`"en"`)},
			{Key: "buflen_ms", Type: "integer", Default: raw(`0`), Min: raw(`0`)},
			{Key: "word_gap", Type: "integer", Default: raw(`0`), Min: raw(`0`)},
			{Key: "punctuation", Type: "string", Default: raw(`"none"`), Enum: raw(`["none","some","all"]`)},
			{Key: "capitals", Type: "integer", Default: raw(`0`), Min: raw(`0`)},
			{Key: "capital_pitch_rise", Type: "integer", Default: raw(`800`), Min: raw(`0`)},
			{Key: "pitch_range_baseline", Type: "integer", Default: raw(`50`), Min: raw(`0`), Max: raw(`100`)},
			{Key: "sound_icons_dir", Type: "path", Default: raw(`""`)},
			{Key: "rate_min", Type: "integer", Default: raw(`80`), Min: raw(`1`), Max: raw(`3000`)},
			{Key: "rate_normal", Type: "integer", Default: raw(`175`), Min: raw(`1`), Max: raw(`3000`)},
			{Key: "rate_max", Type: "integer", Default: raw(`450`), Min: raw(`1`), Max: raw(`3000`)},
		},
	}
}

// TestClassicEspeakConfigTemplates verifies the classic espeak plugin config
// templates (bundle template and configs/engines/espeak.toml) cover exactly the
// classic plugin schema keys, agree byte-for-byte, and validate against the
// W6 manifest schema with their active defaults.
func TestClassicEspeakConfigTemplates(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	templatePath := filepath.Join(repoRoot, "cmd", "voicego-engine-espeak", "espeak.example.toml")
	configPath := filepath.Join(repoRoot, "configs", "engines", "espeak.toml")
	templateData, err := os.ReadFile(templatePath)
	if err != nil {
		t.Fatalf("read %s: %v", templatePath, err)
	}
	configData, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read %s: %v", configPath, err)
	}
	if !bytes.Equal(templateData, configData) {
		t.Errorf("classic espeak templates differ:\n  %s\n  %s", templatePath, configPath)
	}

	schema := classicEspeakConfigSchema()
	wantKeys := make(map[string]bool, len(schema.Fields))
	for _, f := range schema.Fields {
		wantKeys[f.Key] = true
	}
	commentKeyRE := regexp.MustCompile(`^#\s*([a-z_][a-z0-9_]*)\s*=`)
	activeKeyRE := regexp.MustCompile(`^([a-z_][a-z0-9_]*)\s*=`)
	for _, tc := range []struct {
		rel  string
		data []byte
	}{
		{"cmd/voicego-engine-espeak/espeak.example.toml", templateData},
		{"configs/engines/espeak.toml", configData},
	} {
		var doc map[string]any
		if _, err := toml.Decode(string(tc.data), &doc); err != nil {
			t.Fatalf("decode %s: %v", tc.rel, err)
		}
		wantActive := map[string]any{
			"default_voice":    "default",
			"default_language": "en",
			"buflen_ms":        int64(0),
			"word_gap":         int64(0),
			"punctuation":      "none",
			"capitals":         int64(0),
		}
		if !reflect.DeepEqual(doc, wantActive) {
			t.Errorf("%s active keys = %#v, want %#v", tc.rel, doc, wantActive)
		}
		seen := make(map[string]bool)
		for key := range doc {
			if !wantKeys[key] {
				t.Errorf("%s active key %q is missing from the classic plugin config schema", tc.rel, key)
			}
			seen[key] = true
		}
		for _, line := range strings.Split(string(tc.data), "\n") {
			s := strings.TrimSpace(line)
			if m := commentKeyRE.FindStringSubmatch(s); m != nil {
				if !wantKeys[m[1]] {
					t.Errorf("%s commented key %q is missing from the classic plugin config schema", tc.rel, m[1])
				}
				seen[m[1]] = true
			} else if m := activeKeyRE.FindStringSubmatch(s); m != nil {
				if !wantKeys[m[1]] {
					t.Errorf("%s active key %q is missing from the classic plugin config schema", tc.rel, m[1])
				}
				seen[m[1]] = true
			}
		}
		for key := range wantKeys {
			if !seen[key] {
				t.Errorf("%s does not document classic config key %q", tc.rel, key)
			}
		}
		for _, d := range lint.ValidateEngineConfigWithEnums("espeak", tc.data, schema, nil) {
			if d.Severity == lint.SeverityError {
				t.Errorf("%s failed classic schema validation at %q: %s", tc.rel, d.Path, d.Message)
			}
		}
	}
}

// TestClassicEspeakDropInExample loads examples/engines.d/espeak.toml through
// the real loader as a user drop-in alongside the seeded plugin template and
// verifies enabled/drop-in provenance, config expansion, and root override
// shadowing.
func TestClassicEspeakDropInExample(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	dropInData, err := os.ReadFile(filepath.Join(repoRoot, "examples", "engines.d", "espeak.toml"))
	if err != nil {
		t.Fatalf("read example drop-in: %v", err)
	}
	templateData, err := os.ReadFile(filepath.Join(repoRoot, "configs", "engines", "espeak.toml"))
	if err != nil {
		t.Fatalf("read classic template: %v", err)
	}

	base := t.TempDir()
	home := filepath.Join(base, "home")
	xdg := filepath.Join(home, ".config")
	rootDir := filepath.Join(xdg, "voicego")
	dropDir := filepath.Join(rootDir, "engines.d")
	seedDir := filepath.Join(rootDir, "engines")
	for _, dir := range []string{home, xdg, rootDir, dropDir, seedDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatalf("chmod %s: %v", dir, err)
		}
	}
	dropPath := filepath.Join(dropDir, "espeak.toml")
	seedPath := filepath.Join(seedDir, "espeak.toml")
	if err := os.WriteFile(dropPath, dropInData, 0o644); err != nil {
		t.Fatalf("write drop-in: %v", err)
	}
	if err := os.Chmod(dropPath, 0o644); err != nil {
		t.Fatalf("chmod drop-in: %v", err)
	}
	if err := os.WriteFile(seedPath, templateData, 0o600); err != nil {
		t.Fatalf("write seeded config: %v", err)
	}
	if err := os.Chmod(seedPath, 0o600); err != nil {
		t.Fatalf("chmod seeded config: %v", err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", xdg)

	writeRoot := func(name string, body string) string {
		t.Helper()
		path := filepath.Join(rootDir, name)
		text := "[transports.unix]\nenabled = true\npath = \"" + filepath.Join(base, "voicego.sock") + "\"\n\n" +
			"[defaults]\nengine = \"espeak\"\noutput_module = \"null\"\n\n" +
			body
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
		if err := os.Chmod(path, 0o600); err != nil {
			t.Fatalf("chmod %s: %v", path, err)
		}
		return path
	}

	loaded, err := config.Load(t.Context(), writeRoot("voicego.toml", "[engines]\nplugin_dir = \""+filepath.Join(base, "libexec")+"\"\n"))
	if err != nil {
		t.Fatalf("Load with example drop-in: %v", err)
	}
	if len(loaded.Root.Engines.Engine) != 1 {
		t.Fatalf("engines = %+v, want exactly one drop-in espeak entry", loaded.Root.Engines.Engine)
	}
	e := loaded.Root.Engines.Engine[0]
	if e.Name != "espeak" || !e.DropIn || e.DropInPath == "" {
		t.Errorf("drop-in entry = %+v, want espeak drop-in provenance", e)
	}
	if !e.Enabled || !e.EnabledSet {
		t.Errorf("drop-in espeak Enabled=%v EnabledSet=%v, want true/true", e.Enabled, e.EnabledSet)
	}
	if e.Load != config.LoadEagerToken {
		t.Errorf("drop-in espeak Load = %q, want eager", e.Load)
	}
	if e.Validate != config.EngineValidateWarn {
		t.Errorf("drop-in espeak Validate = %q, want warn", e.Validate)
	}
	if want := filepath.Join(xdg, "voicego", "engines", "espeak.toml"); e.Config != want {
		t.Errorf("drop-in espeak Config = %q, want %q (HOME-expanded)", e.Config, want)
	}
	if len(loaded.ShadowedDropIns) != 0 {
		t.Errorf("ShadowedDropIns = %+v, want none", loaded.ShadowedDropIns)
	}
	if !bytes.Equal(loaded.EngineConfigBytes["espeak"], templateData) {
		t.Errorf("loaded seeded espeak config differs from the classic template")
	}

	overrideRoot := writeRoot("voicego-override.toml",
		"[engines]\nplugin_dir = \""+filepath.Join(base, "libexec")+"\"\n\n"+
			"[[engines.engine]]\nname = \"espeak\"\nenabled = false\n")
	override, err := config.Load(t.Context(), overrideRoot)
	if err != nil {
		t.Fatalf("Load with root override: %v", err)
	}
	if len(override.Root.Engines.Engine) != 1 || override.Root.Engines.Engine[0].DropIn ||
		override.Root.Engines.Engine[0].Enabled {
		t.Errorf("root override engines = %+v, want one disabled root espeak entry", override.Root.Engines.Engine)
	}
	if len(override.ShadowedDropIns) != 1 || override.ShadowedDropIns[0].Name != "espeak" ||
		override.ShadowedDropIns[0].WinnerSource != config.ShadowSourceRoot {
		t.Errorf("override ShadowedDropIns = %+v, want espeak shadowed by root", override.ShadowedDropIns)
	}
}
