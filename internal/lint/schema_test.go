package lint

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	enginehost "voicego/internal/plugin"
)

func raw(s string) json.RawMessage { return json.RawMessage(s) }

func hasDiag(diags []Diagnostic, sev Severity, path, substr string) bool {
	for _, d := range diags {
		if d.Severity == sev && (path == "" || d.Path == path) && strings.Contains(d.Message, substr) {
			return true
		}
	}
	return false
}

func TestValidateEngineConfig_NoSchemaAndSyntax(t *testing.T) {
	diags := ValidateEngineConfig("eng", []byte("a = 1\n"), nil)
	if len(diags) != 1 || diags[0].Severity != SeverityInfo ||
		diags[0].Message != "no schema metadata for engine eng (generic checks only)" {
		t.Fatalf("no-schema diags = %+v", diags)
	}

	diags = ValidateEngineConfig("eng", []byte("not = [toml\n"), nil)
	if len(diags) != 1 || diags[0].Severity != SeverityError || !strings.Contains(diags[0].Message, "parse engine config") {
		t.Fatalf("syntax diags = %+v", diags)
	}

	diags = ValidateEngineConfig("eng", []byte("a = 1\n"), &enginehost.PluginConfigSchema{Schema: 2})
	if len(diags) != 1 || diags[0].Severity != SeverityInfo || !strings.Contains(diags[0].Message, "unsupported config_schema version 2") {
		t.Fatalf("unsupported version diags = %+v", diags)
	}
}

func TestValidateEngineConfig_SchemaV1(t *testing.T) {
	schema := &enginehost.PluginConfigSchema{
		Schema: 1,
		Fields: []enginehost.PluginConfigField{
			{Key: "api_key", Type: "string", Required: true},
			{Key: "mode", Type: "string", Required: true, Default: raw(`"default"`)},
			{Key: "rate", Type: "integer", Min: raw(`0`), Max: raw(`100`)},
			{Key: "gain", Type: "number", Min: raw(`0.5`), Max: raw(`2.5`)},
			{Key: "enabled", Type: "boolean"},
			{Key: "voice", Type: "string", Enum: raw(`["a","b"]`)},
			{Key: "model", Type: "string", EnumSource: "voices"},
			{Key: "slug", Type: "string", Pattern: `[a-z]+[0-9]*`},
			{Key: "tags", Type: "string_list"},
			{Key: "params", Type: "table"},
			{Key: "params.rate", Type: "integer", Min: raw(`1`)},
			{Key: "params.scale", Type: "number"},
			{Key: "raw", Type: "table"},
		},
	}

	valid := `
api_key = "secret"
rate = 100
gain = 0.5
enabled = true
voice = "a"
model = "v1"
slug = "abc123"
tags = ["x", "y"]

[params]
rate = 2
scale = 1.5

[raw]
anything = "goes"

[raw.nested]
k = 1
`
	diags := ValidateEngineConfigWithEnums("eng", []byte(valid), schema, map[string][]string{"voices": {"v1"}})
	if len(diags) != 0 {
		t.Fatalf("valid config produced diagnostics: %+v", diags)
	}

	invalid := `
rate = 101
gain = 0.1
enabled = "yes"
voice = "c"
model = "v9"
slug = "ABC"
tags = ["ok", 3]
bogus = true

[params]
rate = 0
unknown_param = 1
`
	diags = ValidateEngineConfigWithEnums("eng", []byte(invalid), schema, map[string][]string{"voices": {"v1"}})
	checks := []struct {
		sev    Severity
		path   string
		substr string
	}{
		{SeverityError, "api_key", "missing required key"},
		{SeverityError, "bogus", "unknown key"},
		{SeverityError, "rate", "maximum"},
		{SeverityError, "gain", "minimum"},
		{SeverityError, "enabled", "expected boolean"},
		{SeverityError, "voice", "allowed values"},
		{SeverityWarning, "model", "voices list"},
		{SeverityError, "slug", "pattern"},
		{SeverityError, "tags", "expected string_list"},
		{SeverityError, "params.rate", "minimum"},
		{SeverityError, "params.unknown_param", "unknown key"},
	}
	for _, c := range checks {
		if !hasDiag(diags, c.sev, c.path, c.substr) {
			t.Errorf("missing diagnostic sev=%s path=%s substr=%q in %+v", c.sev, c.path, c.substr, diags)
		}
	}
	// "mode" has a default, so its absence is not an error.
	if hasDiag(diags, SeverityError, "mode", "missing required") {
		t.Errorf("defaulted required field reported missing: %+v", diags)
	}
	// enum_source must warn, not error.
	for _, d := range diags {
		if d.Path == "model" && d.Severity == SeverityError {
			t.Errorf("enum_source mismatch must be warning, got %+v", d)
		}
	}
}

func TestValidateEngineConfig_AdditionalKeysAndTableType(t *testing.T) {
	openSchema := &enginehost.PluginConfigSchema{
		Schema:         1,
		AdditionalKeys: true,
		Fields: []enginehost.PluginConfigField{
			{Key: "tbl", Type: "table"},
			{Key: "tbl.known", Type: "string"},
		},
	}
	diags := ValidateEngineConfig("eng", []byte("extra = 1\n[tbl]\nknown = \"x\"\nmore = 2\n"), openSchema)
	if len(diags) != 0 {
		t.Fatalf("additional_keys=true diagnostics = %+v", diags)
	}

	diags = ValidateEngineConfig("eng", []byte("tbl = \"not-table\"\n"), openSchema)
	if !hasDiag(diags, SeverityError, "tbl", "expected table") {
		t.Fatalf("table type diags = %+v", diags)
	}

	diags = ValidateEngineConfig("eng", []byte("[tbl]\nknown = 5\n"), openSchema)
	if !hasDiag(diags, SeverityError, "tbl.known", "expected string") {
		t.Fatalf("nested type diags = %+v", diags)
	}
}

func TestValidateEngineConfigFile_ManifestLookupAndNoMutation(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "eng.toml")
	original := "rate = 500\n"
	if err := os.WriteFile(cfgPath, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	core := filepath.Join(dir, "core-engines")
	manifestDir := filepath.Join(core, "eng")
	if err := os.MkdirAll(manifestDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `{
		"schema_version": 1,
		"engine": "eng",
		"config_schema": {
			"schema": 1,
			"additional_keys": false,
			"fields": [
				{"key": "rate", "type": "integer", "min": 0, "max": 100},
				{"key": "missing_required", "type": "string", "required": true}
			]
		}
	}`
	if err := os.WriteFile(filepath.Join(manifestDir, "plugin.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := enginehost.ManifestLookupOptions{
		StateHome: filepath.Join(dir, "state"),
		DataHome:  filepath.Join(dir, "data"),
		Prefix:    dir,
		CoreDirs:  []string{core},
	}
	diags, err := ValidateEngineConfigFile("eng", cfgPath, &opts)
	if err != nil {
		t.Fatalf("ValidateEngineConfigFile: %v", err)
	}
	if !hasDiag(diags, SeverityError, "rate", "maximum") ||
		!hasDiag(diags, SeverityError, "missing_required", "missing required key") {
		t.Fatalf("manifest schema diagnostics = %+v", diags)
	}
	after, _ := os.ReadFile(cfgPath)
	if string(after) != original {
		t.Fatalf("config file modified: %q", after)
	}

	// No manifest anywhere: generic fallback info diagnostic.
	emptyOpts := enginehost.ManifestLookupOptions{
		StateHome: filepath.Join(dir, "state-empty"),
		DataHome:  filepath.Join(dir, "data-empty"),
		Prefix:    dir,
		CoreDirs:  []string{filepath.Join(dir, "empty-core")},
	}
	diags, err = ValidateEngineConfigFile("eng", cfgPath, &emptyOpts)
	if err != nil {
		t.Fatalf("ValidateEngineConfigFile no manifest: %v", err)
	}
	if len(diags) != 1 || diags[0].Severity != SeverityInfo ||
		diags[0].Message != "no schema metadata for engine eng (generic checks only)" {
		t.Fatalf("no-manifest diagnostics = %+v", diags)
	}

	if _, err := ValidateEngineConfigFile("eng", filepath.Join(dir, "missing.toml"), &emptyOpts); err == nil {
		t.Fatal("expected read error for missing config file")
	}
}
