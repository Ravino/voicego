package configedit

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"voicego/internal/config"
	"voicego/internal/lint"
	enginehost "voicego/internal/plugin"
	"voicego/internal/tomlspan"
)

func TestValidateFastRootSchemaAndOverlay(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()

	if diags := f.svc.Validate(ctx, nil, ValidateOptions{}); diagsHaveError(diags) {
		t.Fatalf("base config validation errors: %+v", diags)
	}

	// Overlay-based validation reports root schema errors without touching disk.
	badRoot := strings.Replace(f.rootText, `log_level = "info"`, `log_level = "loud"`, 1)
	badRoot = strings.Replace(badRoot, `log_level = "loud"`, "log_level = \"loud\"\nqueue_size = 4096", 1)
	cs := &ChangeSet{Overlay: map[string][]byte{f.rootPath: []byte(badRoot)}}
	diags := f.svc.Validate(ctx, cs, ValidateOptions{})
	if !hasDiag(diags, lint.SeverityError, "not in enum") {
		t.Fatalf("missing enum diagnostic: %+v", diags)
	}
	if !hasDiag(diags, lint.SeverityError, "above maximum") && !hasDiag(diags, lint.SeverityError, "queue_size") {
		t.Fatalf("missing range diagnostic: %+v", diags)
	}
	if got := string(testRead(t, f.rootPath)); got != f.rootText {
		t.Fatal("Validate mutated disk root")
	}

	// A nil service is reported as a diagnostic.
	var nilSvc *Service
	diags = nilSvc.Validate(ctx, nil, ValidateOptions{})
	wantDiag(t, diags, lint.SeverityError, "nil service")

	// Unparsable TOML overlay yields a parse/load error.
	cs = &ChangeSet{Overlay: map[string][]byte{f.rootPath: []byte("[broken")}}
	diags = f.svc.Validate(ctx, cs, ValidateOptions{})
	if !diagsHaveError(diags) {
		t.Fatalf("broken TOML had no error: %+v", diags)
	}
}

func TestValidateLegacyAndWarnings(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()

	// Legacy config (no engines) emits an info diagnostic.
	legacy := f.rootText
	if i := strings.Index(legacy, "[[engines.engine]]"); i >= 0 {
		legacy = legacy[:i]
	}
	testWrite(t, f.rootPath, []byte(legacy), 0o600)
	diags := f.svc.Validate(ctx, nil, ValidateOptions{})
	wantDiag(t, diags, lint.SeverityInfo, "legacy config")
	if diagsHaveError(diags) {
		t.Fatalf("legacy validation errors: %+v", diags)
	}

	// An explicit empty [engines] table is an error.
	explicit := legacy + "\n[engines]\n"
	testWrite(t, f.rootPath, []byte(explicit), 0o600)
	diags = f.svc.Validate(ctx, nil, ValidateOptions{})
	wantDiag(t, diags, lint.SeverityError, "zero engines configured")
	if !hasDiag(diags, lint.SeverityError, "zero engines configured") {
		t.Fatalf("missing explicit engines error: %+v", diags)
	}

	// Restore root, add server.socket (ignored warning) and a shadowed drop-in.
	withSocket := strings.Replace(f.rootText,
		"# keep this comment\n",
		"# keep this comment\nsocket = \"/tmp/ignored.sock\"\n", 1)
	testWrite(t, f.rootPath, []byte(withSocket), 0o600)

	dropDir := f.paths.EngineDirs()[0]
	testMkdir(t, dropDir, 0o700)
	dropConfig := filepath.Join(f.paths.EngineConfigDir(), "alpha-drop.toml")
	testWrite(t, dropConfig, []byte("voice = \"en\"\n"), 0o600)
	dropStanza := "[[engines.engine]]\nname = \"alpha\"\nconfig = " + tomlspan.FormatString(dropConfig) + "\n"
	testWrite(t, filepath.Join(dropDir, "alpha.toml"), []byte(dropStanza), 0o600)

	diags = f.svc.Validate(ctx, nil, ValidateOptions{})
	if !hasDiag(diags, lint.SeverityWarning, "both [transports.*] and legacy [server].socket are set") {
		t.Fatalf("missing server.socket warning: %+v", diags)
	}
	if !hasDiag(diags, lint.SeverityWarning, `drop-in engine "alpha"`) {
		t.Fatalf("missing shadowed drop-in warning: %+v", diags)
	}

	// Duplicate or invalid endpoint IDs in legacy endpoint validation.
	f2 := newTestFixture(t)
	legacyOut := "name = \"null\"\nendpoint = \"auto\"\n"
	testWrite(t, f2.outPath, []byte(legacyOut), 0o600)
	legacyRoot := f2.rootText
	if i := strings.Index(legacyRoot, "[[engines.engine]]"); i >= 0 {
		legacyRoot = legacyRoot[:i]
	}
	testWrite(t, f2.rootPath, []byte(legacyRoot), 0o600)
	diags = f2.svc.Validate(ctx, nil, ValidateOptions{})
	wantDiag(t, diags, lint.SeverityError, `endpoint ID must not be "auto"`)
	testWrite(t, f2.outPath, []byte("name = \"null\"\nendpoint = \"bad id\"\n"), 0o600)
	diags = f2.svc.Validate(ctx, nil, ValidateOptions{})
	wantDiag(t, diags, lint.SeverityError, "invalid endpoint ID")
	testWrite(t, f2.outPath, []byte("name = \"null\"\nendpoint = \"dup\"\n"), 0o600)
	testWrite(t, f2.rootPath, []byte(strings.Replace(legacyRoot,
		"[[include.output]]\npath = "+quoteTOML(f2.outPath)+"\n",
		"[[include.output]]\npath = "+quoteTOML(f2.outPath)+"\n\n[[include.output]]\npath = "+quoteTOML(f2.outPath)+"\n", 1)), 0o600)
	diags = f2.svc.Validate(ctx, nil, ValidateOptions{})
	wantDiag(t, diags, lint.SeverityError, "duplicate endpoint ID")
}

func TestValidateEndpointHintsAndEngineConfig(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()

	// Invalid typed hint on a known endpoint kind.
	testWrite(t, f.outPath, []byte("endpoint = \"alsa-main\"\nname = \"alsa\"\nperiod_us = 0\n"), 0o600)
	diags := f.svc.Validate(ctx, nil, ValidateOptions{})
	if !hasDiag(diags, lint.SeverityError, "below minimum") {
		t.Fatalf("missing endpoint hint error: %+v", diags)
	}
	// Unknown endpoint keys are allowed.
	testWrite(t, f.outPath, []byte("endpoint = \"null\"\nname = \"null\"\ncustom = 1\n"), 0o600)
	diags = f.svc.Validate(ctx, nil, ValidateOptions{})
	if diagsHaveError(diags) {
		t.Fatalf("unexpected errors for unknown endpoint key: %+v", diags)
	}
	testWrite(t, f.outPath, []byte(f.outText), 0o600)

	// Engine config validated against manifest schema.
	f.setEngineResolvers(map[string]EngineMetadata{"alpha": {
		Found: true, HasSchema: true, SchemaVersion: 1,
		Schema: &enginehost.PluginConfigSchema{Schema: 1, Fields: []enginehost.PluginConfigField{
			{Key: "voice", Type: "string"},
			{Key: "rate", Type: "integer", Min: json.RawMessage("10")},
		}},
	}})
	testWrite(t, f.enginePath, []byte("voice = \"en\"\nrate = 5\n"), 0o600)
	diags = f.svc.Validate(ctx, nil, ValidateOptions{})
	wantDiag(t, diags, lint.SeverityError, "rate")
	foundPath := false
	for _, d := range diags {
		if d.Path == f.enginePath+":rate" {
			foundPath = true
		}
	}
	if !foundPath {
		t.Fatalf("engine config diagnostic path missing: %+v", diags)
	}
	testWrite(t, f.enginePath, []byte("voice = \"en\"\nunknown = true\n"), 0o600)
	diags = f.svc.Validate(ctx, nil, ValidateOptions{})
	wantDiag(t, diags, lint.SeverityError, "unknown")

	// Unsupported schema version yields info warning, not a hard error.
	f.setEngineResolvers(map[string]EngineMetadata{"alpha": {
		Found: true, HasSchema: true, SchemaVersion: 2, Warning: "unsupported config_schema version; using generic fallback",
	}})
	testWrite(t, f.enginePath, []byte(f.engineText), 0o600)
	diags = f.svc.Validate(ctx, nil, ValidateOptions{})
	wantDiag(t, diags, lint.SeverityInfo, "unsupported config_schema version")
	if diagsHaveError(diags) {
		t.Fatalf("unsupported schema produced errors: %+v", diags)
	}

	// Invalid engine config TOML syntax.
	f.setEngineResolvers(map[string]EngineMetadata{})
	testWrite(t, f.enginePath, []byte("[broken"), 0o600)
	diags = f.svc.Validate(ctx, nil, ValidateOptions{})
	wantDiag(t, diags, lint.SeverityError, "engine")
	f.resetFiles()
}

func TestValidateDeepAndViews(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()

	// Deep validation on an invalid candidate surfaces the fast error and
	// remains bounded by the supplied timeout.
	badRoot := strings.Replace(f.rootText, `log_level = "info"`, `log_level = "loud"`, 1)
	cs := &ChangeSet{Overlay: map[string][]byte{f.rootPath: []byte(badRoot)}}
	diags := f.svc.Validate(ctx, cs, ValidateOptions{Deep: true, Timeout: time.Second, WorkDir: f.base})
	if !hasDiag(diags, lint.SeverityError, "not in enum") {
		t.Fatalf("deep validation missing fast error: %+v", diags)
	}

	loaded, err := f.svc.Load(ctx)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.Root.Defaults.Engine != "alpha" {
		t.Fatalf("loaded defaults = %+v", loaded.Root.Defaults)
	}
	digest, err := f.svc.Digest(ctx)
	if err != nil || digest == "" || digest != config.DigestInputs(loaded) {
		t.Fatalf("Digest = %q, %v", digest, err)
	}

	// LoadWithOverlay observes candidate bytes without writing them.
	ov := map[string][]byte{
		f.rootPath: []byte(strings.Replace(f.rootText, `engine = "alpha"`, `engine = "beta"`, 1)),
	}
	overlaid, err := f.svc.LoadWithOverlay(ctx, ov)
	if err != nil || overlaid.Root.Defaults.Engine != "beta" {
		t.Fatalf("LoadWithOverlay = %+v, %v", overlaid, err)
	}
	if got := string(testRead(t, f.rootPath)); got != f.rootText {
		t.Fatal("LoadWithOverlay wrote disk")
	}

	// Corrupt root reports a structured load error.
	testWrite(t, f.rootPath, []byte("[broken"), 0o600)
	_, err = f.svc.Load(ctx)
	wantExit(t, err, ExitValidation)
	if !strings.Contains(err.Error(), "load") || !strings.Contains(err.Error(), f.rootPath) {
		t.Fatalf("load error = %v", err)
	}
	if diags := ValidateLoaded(f.rootPath, err); !diagsHaveError(diags) {
		t.Fatalf("ValidateLoaded = %+v", diags)
	}
	if diags := ValidateLoaded(f.rootPath, nil); diags != nil {
		t.Fatalf("ValidateLoaded(nil) = %+v", diags)
	}
	f.resetFiles()

	// Engine override references are reported on the endpoint.
	withOverride := strings.Replace(f.rootText,
		"config = "+quoteTOML(f.enginePath)+"\n",
		"config = "+quoteTOML(f.enginePath)+"\noutput_module = \"null\"\n", 1)
	testWrite(t, f.rootPath, []byte(withOverride), 0o600)
	info, err := f.svc.ShowEndpoint(ctx, "null")
	if err != nil {
		t.Fatalf("ShowEndpoint: %v", err)
	}
	if len(info.EngineOverrides) != 1 || info.EngineOverrides[0] != "alpha" {
		t.Fatalf("EngineOverrides = %+v", info.EngineOverrides)
	}

	// OverlayForChanges includes resolved and logical keys, omitting deletes.
	cs = &ChangeSet{
		Files: []FileChange{
			{LogicalPath: "/logical/a.toml", ResolvedPath: "/res/a.toml", After: []byte("x = 1\n"), AfterExists: true},
			{LogicalPath: "/logical/b.toml", ResolvedPath: "/res/b.toml", Delete: true},
		},
		Overlay: map[string][]byte{"/extra": []byte("y = 2\n")},
	}
	got := OverlayForChanges(cs)
	if string(got["/res/a.toml"]) != "x = 1\n" || string(got["/logical/a.toml"]) != "x = 1\n" {
		t.Fatalf("OverlayForChanges = %+v", got)
	}
	if _, ok := got["/res/b.toml"]; ok {
		t.Fatal("deleted file present in overlay")
	}
	if string(got["/extra"]) != "y = 2\n" {
		t.Fatalf("extra overlay missing: %+v", got)
	}
	if OverlayForChanges(nil) != nil {
		t.Fatal("nil ChangeSet overlay not nil")
	}
	if diags := ValidateLoaded(f.rootPath, errors.New("plain error")); !diagsHaveError(diags) {
		t.Fatalf("ValidateLoaded plain error = %+v", diags)
	}
}
