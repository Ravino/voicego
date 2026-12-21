package enginehost

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeManifestFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir manifest dir: %v", err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write manifest %s: %v", path, err)
	}
}

func writeLedgerFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir ledger dir: %v", err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write ledger %s: %v", path, err)
	}
}

const validRHVoiceManifest = `{
  "schema_version": 1,
  "engine": "rhvoice",
  "plugin_version": "0.4.0",
  "display_name": "RHVoice speech engine",
  "description": "Multi-voice TTS engine.",
  "unknown_additive_field": {"ignored": true},
  "engine_defaults": {"load": "eager", "config_template": "rhvoice.example.toml"},
  "config_schema": {
    "schema": 1,
    "additional_keys": false,
    "fields": [
      {"key": "voice", "type": "string", "default": "en", "enum_source": "voices", "future_attr": 1},
      {"key": "sample_rate", "type": "integer", "min": 8000, "max": 96000, "default": 22050},
      {"key": "data_path", "type": "path", "required": true}
    ]
  }
}`

func TestLookupPluginManifestLedgerBundle(t *testing.T) {
	t.Parallel()
	state := safeDir(t)
	data := safeDir(t)
	core := safeDir(t)
	const engine = "rhvoice"

	writeLedgerFile(t, filepath.Join(state, "voicego", "plugins", engine+".json"),
		`{"schema_version":1,"engine":"rhvoice","active":"0.4.0"}`)
	manifestPath := filepath.Join(data, "voicego", "plugins", engine, "0.4.0", PluginManifestFilename)
	writeManifestFile(t, manifestPath, validRHVoiceManifest)
	// A valid core manifest exists too; ledger active bundle must win.
	writeManifestFile(t, filepath.Join(core, engine, PluginManifestFilename), validRHVoiceManifest)

	opts := ManifestLookupOptions{
		StateHome: state,
		DataHome:  data,
		CoreDirs:  []string{core},
	}
	res, err := opts.Lookup(engine)
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if res.Location.Source != ManifestSourceLedger || res.Location.Version != "0.4.0" {
		t.Errorf("location = %+v, want ledger version 0.4.0", res.Location)
	}
	if res.Location.Path != manifestPath {
		t.Errorf("manifest path = %q, want %q", res.Location.Path, manifestPath)
	}
	m := res.Manifest
	if m.SchemaVersion != 1 || m.Engine != engine || m.PluginVersion != "0.4.0" ||
		m.DisplayName != "RHVoice speech engine" {
		t.Errorf("manifest identity = %+v", m)
	}
	if m.EngineDefaults == nil || m.EngineDefaults.Load != "eager" ||
		m.EngineDefaults.ConfigTemplate != "rhvoice.example.toml" {
		t.Errorf("engine_defaults = %+v", m.EngineDefaults)
	}
	cs := m.ConfigSchemaV1()
	if cs == nil {
		t.Fatal("ConfigSchemaV1() = nil, want schema 1")
	}
	if cs.AdditionalKeys || len(cs.Fields) != 3 {
		t.Fatalf("config_schema = %+v", cs)
	}
	if cs.Fields[0].Key != "voice" || cs.Fields[0].EnumSource != "voices" {
		t.Errorf("field[0] = %+v", cs.Fields[0])
	}
	if cs.Fields[1].Key != "sample_rate" || string(cs.Fields[1].Min) != "8000" ||
		string(cs.Fields[1].Max) != "96000" || string(cs.Fields[1].Default) != "22050" {
		t.Errorf("field[1] = %+v", cs.Fields[1])
	}
	if cs.Fields[2].Key != "data_path" || !cs.Fields[2].Required {
		t.Errorf("field[2] = %+v", cs.Fields[2])
	}
}

func TestLookupPluginManifestActivationSymlinkAndFlat(t *testing.T) {
	t.Parallel()
	data := safeDir(t)
	plugins := filepath.Join(data, "voicego", "plugins")
	versionDir := filepath.Join(plugins, "rhvoice", "1.2.3")
	if err := os.MkdirAll(versionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(versionDir, "voicego-engine-rhvoice")
	if err := os.WriteFile(binary, []byte("#!/bin/true\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(versionDir, PluginManifestFilename)
	writeManifestFile(t, manifestPath, strings.ReplaceAll(validRHVoiceManifest, `"0.4.0"`, `"1.2.3"`))
	if err := os.Symlink(filepath.Join("rhvoice", "1.2.3", "voicego-engine-rhvoice"),
		filepath.Join(plugins, "voicego-engine-rhvoice")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	// Flat legacy install: no ledger, no bundle, no core metadata.
	flat := filepath.Join(plugins, "voicego-engine-piper")
	if err := os.WriteFile(flat, []byte("#!/bin/true\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	opts := ManifestLookupOptions{
		StateHome: safeDir(t),
		DataHome:  data,
		CoreDirs:  []string{},
	}
	res, err := opts.Lookup("rhvoice")
	if err != nil {
		t.Fatalf("Lookup via activation symlink: %v", err)
	}
	if res.Location.Source != ManifestSourceBundle || res.Location.Version != "1.2.3" {
		t.Errorf("location = %+v, want bundle version 1.2.3", res.Location)
	}
	if res.Location.Path != manifestPath {
		t.Errorf("path = %q, want %q", res.Location.Path, manifestPath)
	}
	if res.Manifest.PluginVersion != "1.2.3" {
		t.Errorf("plugin_version = %q, want 1.2.3", res.Manifest.PluginVersion)
	}

	// Flat binary installs continue to work; metadata lookup is optional.
	if _, err := opts.Lookup("piper"); !errors.Is(err, ErrPluginManifestNotFound) {
		t.Fatalf("flat piper Lookup err = %v, want ErrPluginManifestNotFound", err)
	}

	// Flat binary + core metadata: lookup falls through to core.
	core := safeDir(t)
	coreManifest := filepath.Join(core, "piper", PluginManifestFilename)
	writeManifestFile(t, coreManifest, `{
	  "schema_version": 1,
	  "engine": "piper",
	  "plugin_version": "2.6.0",
	  "config_schema": {"schema": 1, "fields": []}
	}`)
	opts.CoreDirs = []string{core}
	res, err = opts.Lookup("piper")
	if err != nil {
		t.Fatalf("Lookup flat piper core fallback: %v", err)
	}
	if res.Location.Source != ManifestSourceCore || res.Location.Path != coreManifest ||
		res.Location.Version != "" {
		t.Errorf("location = %+v, want core %q", res.Location, coreManifest)
	}
}

func TestLookupPluginManifestCoreOrderAndValidation(t *testing.T) {
	t.Parallel()
	state := safeDir(t)
	data := safeDir(t)
	coreA := safeDir(t)
	coreB := safeDir(t)
	const engine = "espeak-ng"

	// coreA has an invalid manifest (wrong engine) and must be skipped.
	writeManifestFile(t, filepath.Join(coreA, engine, PluginManifestFilename),
		`{"schema_version":1,"engine":"other","plugin_version":"1.0.0"}`)
	// coreB has valid metadata and should win.
	validPath := filepath.Join(coreB, engine, PluginManifestFilename)
	writeManifestFile(t, validPath, `{
	  "schema_version": 1,
	  "engine": "espeak-ng",
	  "plugin_version": "1.0.0",
	  "display_name": "eSpeak NG",
	  "config_schema": {"schema": 1, "fields": [{"key": "voice", "type": "string"}]}
	}`)

	opts := ManifestLookupOptions{
		StateHome: state,
		DataHome:  data,
		CoreDirs:  []string{coreA, coreB},
	}
	res, err := opts.Lookup(engine)
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if res.Location.Source != ManifestSourceCore || res.Location.Path != validPath {
		t.Errorf("location = %+v, want core %q", res.Location, validPath)
	}

	// When only invalid manifests exist, the error reports the skipped
	// candidate and wraps ErrPluginManifestNotFound.
	opts.CoreDirs = []string{coreA}
	_, err = opts.Lookup(engine)
	if !errors.Is(err, ErrPluginManifestNotFound) {
		t.Fatalf("Lookup err = %v, want ErrPluginManifestNotFound", err)
	}
	if !strings.Contains(err.Error(), "does not match requested engine") {
		t.Errorf("err = %v, want invalid-candidate detail", err)
	}

	if _, err := opts.Lookup("../escape"); err == nil {
		t.Fatal("Lookup accepted a path-traversal engine name")
	}
}

func TestLookupPluginManifestConfigSchemaHandling(t *testing.T) {
	t.Parallel()
	state := safeDir(t)
	data := safeDir(t)
	writeLedgerFile(t, filepath.Join(state, "voicego", "plugins", "future.json"),
		`{"schema_version":1,"engine":"future","active":"2.0.0"}`)
	writeManifestFile(t, filepath.Join(data, "voicego", "plugins", "future", "2.0.0", PluginManifestFilename),
		`{"schema_version":1,"engine":"future","plugin_version":"2.0.0",
		  "config_schema":{"schema":2,"fields":[{"key":"x","type":"whatever"}]}}`)

	// An activation symlink escaping the plugins root is ignored (never
	// followed into arbitrary directories); with no other metadata the lookup
	// reports not found.
	plugins := filepath.Join(data, "voicego", "plugins")
	if err := os.MkdirAll(plugins, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := safeDir(t)
	writeManifestFile(t, filepath.Join(outside, "plugin.json"),
		`{"schema_version":1,"engine":"escape","plugin_version":"1.0.0"}`)
	if err := os.Symlink(outside, filepath.Join(plugins, "voicego-engine-escape")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	opts := ManifestLookupOptions{StateHome: state, DataHome: data, CoreDirs: []string{}}
	if _, err := opts.Lookup("escape"); !errors.Is(err, ErrPluginManifestNotFound) {
		t.Errorf("escaping activation symlink err = %v, want ErrPluginManifestNotFound", err)
	}
	res, err := opts.Lookup("future")
	if err != nil {
		t.Fatalf("Lookup with unknown config_schema version: %v", err)
	}
	if res.Manifest.ConfigSchema == nil || res.Manifest.ConfigSchema.Schema != 2 {
		t.Fatalf("config_schema = %+v, want preserved unknown schema 2", res.Manifest.ConfigSchema)
	}
	if res.Manifest.ConfigSchemaV1() != nil {
		t.Error("ConfigSchemaV1() returned schema 2; want nil generic fallback")
	}

	// Unknown schema_version manifests are invalid and skipped.
	writeLedgerFile(t, filepath.Join(state, "voicego", "plugins", "v2.json"),
		`{"schema_version":1,"engine":"v2","active":"1.0.0"}`)
	writeManifestFile(t, filepath.Join(data, "voicego", "plugins", "v2", "1.0.0", PluginManifestFilename),
		`{"schema_version":2,"engine":"v2","plugin_version":"1.0.0"}`)
	if _, err := opts.Lookup("v2"); !errors.Is(err, ErrPluginManifestNotFound) {
		t.Errorf("manifest schema_version 2 err = %v, want ErrPluginManifestNotFound", err)
	}

	// Malformed schema-1 fields are invalid: unsupported type and duplicate key.
	for name, fields := range map[string]string{
		"badtype":   `[{"key":"x","type":"bogus"}]`,
		"dupkey":    `[{"key":"x","type":"string"},{"key":"x","type":"integer"}]`,
		"emptykey":  `[{"key":"","type":"string"}]`,
		"badsource": `[{"key":"x","type":"string","enum_source":"catalog"}]`,
		"badregex":  `[{"key":"x","type":"string","pattern":"("}]`,
	} {
		writeLedgerFile(t, filepath.Join(state, "voicego", "plugins", name+".json"),
			`{"schema_version":1,"engine":"`+name+`","active":"1.0.0"}`)
		writeManifestFile(t, filepath.Join(data, "voicego", "plugins", name, "1.0.0", PluginManifestFilename),
			`{"schema_version":1,"engine":"`+name+`","plugin_version":"1.0.0",
			  "config_schema":{"schema":1,"fields":`+fields+`}}`)
		if _, err := opts.Lookup(name); !errors.Is(err, ErrPluginManifestNotFound) {
			t.Errorf("%s: err = %v, want ErrPluginManifestNotFound", name, err)
			continue
		}
	}

	// A malformed ledger active version (path traversal) is skipped, never
	// joined into a path; core fallback still works.
	core := safeDir(t)
	writeLedgerFile(t, filepath.Join(state, "voicego", "plugins", "escape.json"),
		`{"schema_version":1,"engine":"escape","active":"../../evil"}`)
	corePath := filepath.Join(core, "escape", PluginManifestFilename)
	writeManifestFile(t, corePath, `{"schema_version":1,"engine":"escape","plugin_version":"1.0.0"}`)
	opts.CoreDirs = []string{core}
	res, err = opts.Lookup("escape")
	if err != nil {
		t.Fatalf("Lookup after unsafe ledger active: %v", err)
	}
	if res.Location.Source != ManifestSourceCore || res.Location.Path != corePath {
		t.Errorf("location = %+v, want core %q", res.Location, corePath)
	}
}

func TestDefaultManifestLookupOptionsFromXDG(t *testing.T) {
	// Not parallel: mutates XDG/HOME.
	state := safeDir(t)
	data := safeDir(t)
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_DATA_HOME", data)
	t.Setenv("HOME", safeDir(t))
	opts := DefaultManifestLookupOptions()
	if opts.StateHome != state {
		t.Errorf("StateHome = %q, want %q", opts.StateHome, state)
	}
	if opts.DataHome != data {
		t.Errorf("DataHome = %q, want %q", opts.DataHome, data)
	}
	if opts.Prefix == "" || !filepath.IsAbs(opts.Prefix) {
		t.Errorf("Prefix = %q, want absolute executable prefix", opts.Prefix)
	}
}
