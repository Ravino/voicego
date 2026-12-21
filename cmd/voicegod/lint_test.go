package main

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"voicego/internal/config"
	enginehost "voicego/internal/plugin"
	enginev1 "voicego/pkg/api/engine/v1"
)

// TestLint_ValidConfig: voicegod.toml with one enabled stub engine + null
// sink, no plugin defaults set, valid [defaults] → no error (exit 0).
func TestLint_ValidConfig(t *testing.T) {
	f := setupLintFixture(t, lintFixtureOpts{
		engineName:      "stubeng",
		defEngine:       "stubeng",
		defOutputModule: "null",
	})
	if err := lintConfig(f.rootPath); err != nil {
		t.Fatalf("lintConfig on valid config returned error: %v", err)
	}
}

// TestLint_UnknownGlobalDefaultEngine: [defaults].engine names an engine
// not among the loaded [[engines.engine]] blocks. lint must report it.
func TestLint_UnknownGlobalDefaultEngine(t *testing.T) {
	f := setupLintFixture(t, lintFixtureOpts{
		engineName:      "stubeng",
		defEngine:       "ghost-engine",
		defOutputModule: "null",
	})
	err := lintConfig(f.rootPath)
	if err == nil {
		t.Fatal("lintConfig should have errored on unknown defaults.engine; got nil")
	}
	if !strings.Contains(err.Error(), "ghost-engine") {
		t.Errorf("error message should name the offending engine; got: %v", err)
	}
	if !strings.Contains(err.Error(), "defaults.engine") {
		t.Errorf("error message should call out the offending TOML key; got: %v", err)
	}
}

// TestLint_UnknownGlobalDefaultOutputModule: [defaults].output_module
// names a sink not loaded via [[include.output]]. lint must report it.
func TestLint_UnknownGlobalDefaultOutputModule(t *testing.T) {
	f := setupLintFixture(t, lintFixtureOpts{
		engineName:      "stubeng",
		defEngine:       "stubeng",
		defOutputModule: "phantom-sink",
	})
	err := lintConfig(f.rootPath)
	if err == nil {
		t.Fatal("lintConfig should have errored on unknown defaults.output_module; got nil")
	}
	if !strings.Contains(err.Error(), "phantom-sink") {
		t.Errorf("error message should name the offending sink; got: %v", err)
	}
	if !strings.Contains(err.Error(), "defaults.output_module") {
		t.Errorf("error message should call out the offending TOML key; got: %v", err)
	}
}

// TestLint_PluginDefaultVoiceNotInCatalog: the stub plugin's per-engine
// TOML carries a default_voice the stub's catalog will never advertise.
// lint must report the mismatch.
func TestLint_PluginDefaultVoiceNotInCatalog(t *testing.T) {
	f := setupLintFixture(t, lintFixtureOpts{
		engineName:      "stubeng",
		engineTOMLBody:  `default_voice = "bogus-voice-name-zz9"` + "\n",
		defEngine:       "stubeng",
		defOutputModule: "null",
	})
	err := lintConfig(f.rootPath)
	if err == nil {
		t.Fatal("lintConfig should have errored on unknown plugin default_voice; got nil")
	}
	if !strings.Contains(err.Error(), "bogus-voice-name-zz9") {
		t.Errorf("error message should name the offending voice; got: %v", err)
	}
	if !strings.Contains(err.Error(), `"stubeng"`) {
		t.Errorf("error message should name the offending engine; got: %v", err)
	}
}

// TestLint_LegacyEspeakngName: a config carrying the v2.0.1 legacy
// "espeakng" engine name must bubble up the same FATAL migration message
// `voicegod` produces on a normal start, NOT lint's "engine doesn't
// match" issue. Preserves the v2.0.2 FROZEN-format migration contract.
func TestLint_LegacyEspeakngName(t *testing.T) {
	rootPath := filepath.Join(t.TempDir(), "voicegod.toml")
	body := `[server]
log_level = "warn"
queue_size = 8

[transports.unix]
enabled = true
path = "/tmp/voicegod-lint-test.sock"

[defaults]
engine = "espeakng"
output_module = "null"

[engines]
plugin_dir = "/nonexistent"

[[engines.engine]]
name = "espeakng"
enabled = true
load = "eager"
`
	if err := os.WriteFile(rootPath, []byte(body), 0o600); err != nil {
		t.Fatalf("write root toml: %v", err)
	}
	err := lintConfig(rootPath)
	if err == nil {
		t.Fatal("lintConfig should have errored on legacy 'espeakng' name; got nil")
	}
	if !errors.Is(err, config.ErrLegacyEspeakngName) {
		t.Errorf("error should wrap config.ErrLegacyEspeakngName; got: %v", err)
	}
}

// --------------------------------------------------------------------
// fixture helpers — narrowly scoped to lint tests
// --------------------------------------------------------------------

type lintFixture struct {
	rootPath  string
	pluginDir string
}

type lintFixtureOpts struct {
	engineName      string
	engineTOMLBody  string          // "" → no per-engine config file written
	defEngine       string          // [defaults].engine
	defOutputModule string          // [defaults].output_module
	noPluginDir     bool            // omit [engines].plugin_dir
	noConfig        bool            // omit [[engines.engine]].config
	load            enginehost.Load // zero => LoadEager
	validate        string          // optional validate token ("warn"/"strict")
	extraEngineTOML string          // appended after the primary [[engines.engine]] block
}

// setupLintFixture lays a minimal stub-backed voicegod.toml + null sink
// config in tmp dirs (one per test, t.TempDir takes care of cleanup) and
// returns the path to the root TOML. Reuses pluginDirFor + writeStubTOML
// from integration_stub_test.go (same package).
func setupLintFixture(t *testing.T, opts lintFixtureOpts) lintFixture {
	t.Helper()

	load := opts.load
	pluginDir := pluginDirFor(t, stubEngineSpec{
		name: opts.engineName,
		load: load,
	})

	// Every enabled engine needs a readable config file under the strict
	// config validation now wired into lint. Tests that don't care about the
	// body get a minimal stub file.
	engineBody := opts.engineTOMLBody
	if engineBody == "" {
		engineBody = "# stub engine config\n"
	}
	engineCfgPath := writeStubTOML(t, engineBody)

	rootDir := t.TempDir()

	sinkPath := filepath.Join(rootDir, "sink-null.toml")
	if err := os.WriteFile(sinkPath, []byte("name = \"null\"\n"), 0o600); err != nil {
		t.Fatalf("write sink toml: %v", err)
	}

	var b strings.Builder
	b.WriteString("[server]\n")
	b.WriteString("log_level = \"warn\"\n")
	b.WriteString("queue_size = 8\n\n")
	b.WriteString("[transports.unix]\n")
	b.WriteString("enabled = true\n")
	b.WriteString("path = \"" + shortSocketPath(t, "lint") + "\"\n\n")
	b.WriteString("[defaults]\n")
	b.WriteString("engine = \"" + opts.defEngine + "\"\n")
	b.WriteString("language = \"en\"\n")
	b.WriteString("voice = \"default\"\n")
	b.WriteString("output_module = \"" + opts.defOutputModule + "\"\n\n")
	b.WriteString("[engines]\n")
	if !opts.noPluginDir {
		b.WriteString("plugin_dir = \"" + pluginDir + "\"\n")
	}
	b.WriteString("\n[[engines.engine]]\n")
	b.WriteString("name = \"" + opts.engineName + "\"\n")
	b.WriteString("enabled = true\n")
	if load == enginehost.LoadLazy {
		b.WriteString("load = \"lazy\"\n")
	} else {
		b.WriteString("load = \"eager\"\n")
	}
	if opts.validate != "" {
		b.WriteString("validate = \"" + opts.validate + "\"\n")
	}
	if !opts.noConfig {
		b.WriteString("config = \"" + engineCfgPath + "\"\n")
	}
	if opts.extraEngineTOML != "" {
		b.WriteString(opts.extraEngineTOML)
	}
	b.WriteString("\n[[include.output]]\n")
	b.WriteString("path = \"" + sinkPath + "\"\n")

	rootPath := filepath.Join(rootDir, "voicegod.toml")
	if err := os.WriteFile(rootPath, []byte(b.String()), 0o600); err != nil {
		t.Fatalf("write root toml: %v", err)
	}
	return lintFixture{rootPath: rootPath, pluginDir: pluginDir}
}

// TestLint_ClaimsActivationBeforeBoot verifies --lint runs the same socket
// activation preparation as the normal startup path before any eager engine
// can spawn (MF-1/I-P4 nit).
func TestLint_ClaimsActivationBeforeBoot(t *testing.T) {
	f := setupLintFixture(t, lintFixtureOpts{
		engineName:      "stubeng",
		defEngine:       "stubeng",
		defOutputModule: "null",
	})
	t.Setenv("LISTEN_FDS", "not-a-number")
	t.Setenv("LISTEN_PID", "")
	err := lintConfig(f.rootPath)
	if err == nil || !strings.Contains(err.Error(), "socket activation") {
		t.Fatalf("lintConfig err = %v, want socket activation error before boot", err)
	}
}

// TestLint_ExcludedAndMissingEnginesWarnNotFail: portable all-engines-enabled
// configs must lint cleanly when an optional engine is excluded (validate
// failure / missing runtime library) or its binary is not installed, as long
// as another enabled engine is available and [defaults].engine still names an
// enabled [[engines.engine]] entry.
func TestLint_ExcludedAndMissingEnginesWarnNotFail(t *testing.T) {
	pluginDir := pluginDirFor(t,
		stubEngineSpec{name: "bad", load: enginehost.LoadEager},
		stubEngineSpec{name: "good", load: enginehost.LoadEager},
	)
	badCfg := writeStubTOML(t, `mode = "validate_fail"`)
	goodCfg := writeStubTOML(t, `mode = "silence"`)
	rootDir := t.TempDir()
	sinkPath := filepath.Join(rootDir, "sink-null.toml")
	if err := os.WriteFile(sinkPath, []byte("name = \"null\"\n"), 0o600); err != nil {
		t.Fatalf("write sink toml: %v", err)
	}
	body := `[server]
log_level = "warn"
queue_size = 8

[transports.unix]
enabled = true
path = "` + shortSocketPath(t, "excluded") + `"

[defaults]
engine = "bad"
language = "en"
voice = "default"
output_module = "null"

[engines]
plugin_dir = "` + pluginDir + `"

[[engines.engine]]
name = "bad"
enabled = true
load = "eager"
validate = "warn"
config = "` + badCfg + `"

[[engines.engine]]
name = "good"
enabled = true
load = "eager"
validate = "warn"
config = "` + goodCfg + `"

[[engines.engine]]
name = "ghost"
enabled = true
load = "eager"
validate = "warn"
config = "` + goodCfg + `"

[[include.output]]
path = "` + sinkPath + `"
`
	rootPath := filepath.Join(rootDir, "voicegod.toml")
	if err := os.WriteFile(rootPath, []byte(body), 0o600); err != nil {
		t.Fatalf("write root toml: %v", err)
	}
	if err := lintConfig(rootPath); err != nil {
		t.Fatalf("lintConfig should warn-not-fail on excluded/missing engines with a healthy fallback: %v", err)
	}

	// config.Validate still requires [defaults].engine to name an enabled entry.
	bodyBadDefault := strings.Replace(body, `engine = "bad"`, `engine = "ghost-missing"`, 1)
	if err := os.WriteFile(rootPath, []byte(bodyBadDefault), 0o600); err != nil {
		t.Fatalf("rewrite root toml: %v", err)
	}
	err := lintConfig(rootPath)
	if err == nil || !strings.Contains(err.Error(), "validate config") {
		t.Fatalf("lintConfig with unknown default engine = %v, want config validation error", err)
	}
}

func captureLogger() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return logger, &buf
}

// TestLint_OptionalPluginDirAndConfig: plugin_dir may be omitted (per-user
// default search path is used) and per-engine config may be omitted
// (VOICEGO_PLUGIN_CONFIG absent → plugin defaults).
func TestLint_OptionalPluginDirAndConfig(t *testing.T) {
	f := setupLintFixture(t, lintFixtureOpts{
		engineName:      "stubeng",
		defEngine:       "stubeng",
		defOutputModule: "null",
		noPluginDir:     true,
		noConfig:        true,
	})
	// Put the engine binary in the per-user default search directory.
	xdg, err := os.MkdirTemp("", "vg-xdg-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(xdg) })
	if err := os.Chmod(xdg, 0o755); err != nil {
		t.Fatal(err)
	}
	voicegoDir := filepath.Join(xdg, "voicego")
	userPlugins := filepath.Join(voicegoDir, "plugins")
	if err := os.MkdirAll(userPlugins, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(voicegoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	installPluginBinary(t, userPlugins, filepath.Join(f.pluginDir, "voicego-engine-stubeng"), "voicego-engine-stubeng")
	t.Setenv("XDG_DATA_HOME", xdg)

	logger, buf := captureLogger()
	if err := lintConfigWithLogger(f.rootPath, logger); err != nil {
		t.Fatalf("lint with optional plugin_dir/config failed: %v\nlogs:\n%s", err, buf.String())
	}
}

func TestLint_StrictEagerFailureIsError(t *testing.T) {
	f := setupLintFixture(t, lintFixtureOpts{
		engineName:      "stubeng",
		engineTOMLBody:  "mode = \"validate_fail\"\n",
		defEngine:       "stubeng",
		defOutputModule: "null",
		validate:        "strict",
	})
	err := lintConfig(f.rootPath)
	if err == nil || !strings.Contains(err.Error(), "validate=strict") {
		t.Fatalf("lint err = %v, want validate=strict error", err)
	}
}

func TestLint_StrictLazyFailureForcedAndError(t *testing.T) {
	f := setupLintFixture(t, lintFixtureOpts{
		engineName:      "stubeng",
		engineTOMLBody:  "mode = \"validate_fail\"\n",
		defEngine:       "stubeng",
		defOutputModule: "null",
		load:            enginehost.LoadLazy,
		validate:        "strict",
	})
	err := lintConfig(f.rootPath)
	if err == nil || !strings.Contains(err.Error(), "validate=strict") {
		t.Fatalf("lint err = %v, want forced lazy strict error", err)
	}
}

func TestLint_WarnLazyFailureWarnsNotFails(t *testing.T) {
	f := setupLintFixture(t, lintFixtureOpts{
		engineName:      "stubeng",
		engineTOMLBody:  "mode = \"validate_fail\"\n",
		defEngine:       "stubeng",
		defOutputModule: "null",
		load:            enginehost.LoadLazy,
		validate:        "warn",
	})
	logger, buf := captureLogger()
	if err := lintConfigWithLogger(f.rootPath, logger); err != nil {
		t.Fatalf("warn-mode lazy failure should not fail lint: %v\nlogs:\n%s", err, buf.String())
	}
	logs := buf.String()
	if !strings.Contains(logs, "warn-excluded") {
		t.Errorf("lazy failure not reported as warn-excluded:\n%s", logs)
	}
}

func TestLint_StrictMissingBinaryIsError(t *testing.T) {
	f := setupLintFixture(t, lintFixtureOpts{
		engineName:      "stubeng",
		defEngine:       "stubeng",
		defOutputModule: "null",
		extraEngineTOML: "\n[[engines.engine]]\nname = \"ghost\"\nenabled = true\nvalidate = \"strict\"\n",
	})
	err := lintConfig(f.rootPath)
	if err == nil || !strings.Contains(err.Error(), "validate=strict") || !strings.Contains(err.Error(), "ghost") {
		t.Fatalf("lint err = %v, want strict missing-binary error naming ghost", err)
	}
}

func TestLint_WarnMissingBinaryWarnsNotFails(t *testing.T) {
	f := setupLintFixture(t, lintFixtureOpts{
		engineName:      "stubeng",
		defEngine:       "stubeng",
		defOutputModule: "null",
		extraEngineTOML: "\n[[engines.engine]]\nname = \"ghost\"\nenabled = true\nvalidate = \"warn\"\n",
	})
	logger, buf := captureLogger()
	if err := lintConfigWithLogger(f.rootPath, logger); err != nil {
		t.Fatalf("warn-mode missing binary should not fail lint: %v\nlogs:\n%s", err, buf.String())
	}
	logs := buf.String()
	if !strings.Contains(logs, "enabled engine binary not found") || !strings.Contains(logs, "ghost") {
		t.Errorf("missing-binary warning not logged:\n%s", logs)
	}
}

func TestLint_PermissionErrorFatal(t *testing.T) {
	f := setupLintFixture(t, lintFixtureOpts{
		engineName:      "stubeng",
		defEngine:       "stubeng",
		defOutputModule: "null",
	})
	unsafe := filepath.Join(f.pluginDir, "voicego-engine-unsafe")
	if err := os.WriteFile(unsafe, []byte("#!/bin/true\n"), 0o775); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(unsafe, 0o775); err != nil {
		t.Fatal(err)
	}
	err := lintConfig(f.rootPath)
	if err == nil || !strings.Contains(err.Error(), "group/world writable") || !strings.Contains(err.Error(), unsafe) {
		t.Fatalf("lint err = %v, want permission ERROR naming %s", err, unsafe)
	}
}

func TestLint_ShadowWarning(t *testing.T) {
	f := setupLintFixture(t, lintFixtureOpts{
		engineName:      "stubeng",
		defEngine:       "stubeng",
		defOutputModule: "null",
	})
	xdg, err := os.MkdirTemp("", "vg-xdg-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(xdg) })
	if err := os.Chmod(xdg, 0o755); err != nil {
		t.Fatal(err)
	}
	voicegoDir := filepath.Join(xdg, "voicego")
	userPlugins := filepath.Join(voicegoDir, "plugins")
	if err := os.MkdirAll(userPlugins, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(voicegoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	installPluginBinary(t, userPlugins, filepath.Join(f.pluginDir, "voicego-engine-stubeng"), "voicego-engine-stubeng")
	t.Setenv("XDG_DATA_HOME", xdg)

	logger, buf := captureLogger()
	if err := lintConfigWithLogger(f.rootPath, logger); err != nil {
		t.Fatalf("shadow warning should not fail lint: %v\nlogs:\n%s", err, buf.String())
	}
	logs := buf.String()
	if !strings.Contains(logs, "shadowed by earlier search dir") ||
		!strings.Contains(logs, filepath.Join(userPlugins, "voicego-engine-stubeng")) {
		t.Errorf("shadow warning missing:\n%s", logs)
	}
}

func TestLint_UnconfiguredBinaryWarnedAndNeverSpawned(t *testing.T) {
	f := setupLintFixture(t, lintFixtureOpts{
		engineName:      "stubeng",
		defEngine:       "stubeng",
		defOutputModule: "null",
	})
	marker := filepath.Join(t.TempDir(), "spawned.marker")
	script := filepath.Join(f.pluginDir, "voicego-engine-unconf")
	body := fmt.Sprintf("#!/bin/sh\necho spawned > %q\nexit 1\n", marker)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(script, 0o755); err != nil {
		t.Fatal(err)
	}
	logger, buf := captureLogger()
	if err := lintConfigWithLogger(f.rootPath, logger); err != nil {
		t.Fatalf("unconfigured discovered binary should not fail lint: %v\nlogs:\n%s", err, buf.String())
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("unconfigured engine binary was executed by lint")
	}
	logs := buf.String()
	if !strings.Contains(logs, "not configured/enabled") ||
		!strings.Contains(logs, "engine=unconf") ||
		!strings.Contains(logs, "[[engines.engine]]") {
		t.Errorf("unconfigured warning/snippet missing:\n%s", logs)
	}
}

func validLintCatalog() *enginehost.Catalog {
	return &enginehost.Catalog{
		Info: &enginev1.EngineInfo{
			Name:               "eng",
			ProtocolVersion:    enginev1.ProtocolVersion,
			ProtocolMinor:      enginev1.ProtocolMinor,
			DefaultFormat:      enginev1.PCMFormat_PCM_S16LE,
			DefaultVoice:       "v-en",
			DefaultLanguage:    "en-US",
			DefaultPunctuation: "some",
		},
		Languages: []*enginev1.Language{
			{Code: "en-US", Name: "English"},
		},
		Voices: []*enginev1.Voice{
			{Name: "v-en", Language: "en-US", Gender: "female"},
		},
	}
}

// TestLintEngineCatalog_Valid: a current-contract catalogue produces no fatal
// issues and no warnings through the CLI lint path.
func TestLintEngineCatalog_Valid(t *testing.T) {
	logger, buf := captureLogger()
	issues := lintEngineCatalog("eng", validLintCatalog(), logger)
	if len(issues) != 0 {
		t.Fatalf("lintEngineCatalog(valid) issues = %v, want none", issues)
	}
	if logs := buf.String(); logs != "" {
		t.Fatalf("lintEngineCatalog(valid) logged warnings:\n%s", logs)
	}
}

// TestLintEngineCatalog_ContractViolationsWarn: ADR-0014 catalog validation is
// wired into the CLI lint path; contract violations including invalid
// default_punctuation are reported as warnings (runtime tolerates them).
func TestLintEngineCatalog_ContractViolationsWarn(t *testing.T) {
	logger, buf := captureLogger()
	cat := &enginehost.Catalog{
		Info: &enginev1.EngineInfo{
			Name:               "eng",
			ProtocolVersion:    enginev1.ProtocolVersion,
			ProtocolMinor:      enginev1.ProtocolMinor,
			DefaultFormat:      enginev1.PCMFormat_PCM_S16LE,
			DefaultVoice:       "v",
			DefaultLanguage:    "en-US",
			DefaultPunctuation: "loud",
		},
		Languages: []*enginev1.Language{
			{Code: ""},
			{Code: "en-US"},
			{Code: "en-us"},
			{Code: "bad/tag"},
		},
		Voices: []*enginev1.Voice{
			{Name: "", Language: "en-US"},
			{Name: "v", Language: "en-US", Gender: "robot"},
			{Name: "v", Language: "en-US"},
			{Name: "v2", Language: ""},
			{Name: "v3", Language: "fr-FR"},
			{Name: "v4", Language: "bad/tag", Variant: "bad\tvariant"},
			{Name: "v 5", Language: "en-US"},
		},
	}
	issues := lintEngineCatalog("eng", cat, logger)
	if len(issues) != 0 {
		t.Fatalf("contract violations must be warnings, got fatal issues %v", issues)
	}
	logs := buf.String()
	for _, want := range []string{
		"catalog contract violation",
		"engine=eng",
		"field=info.default_punctuation",
		`default_punctuation \"loud\" is invalid`,
		"field=languages[0].code",
		"language code is empty",
		"not a canonical BCP-47 tag",
		"duplicate language code",
		"field=voices[0].name",
		"voice name is empty",
		"field=voices[1].gender",
		"field=voices[2].name",
		"duplicate voice name",
		"field=voices[3].language",
		`voice \"v2\" has an empty language`,
		"field=voices[4].language",
		"not declared in ListLanguages",
		"field=voices[5].variant",
		"tab/newline/control characters",
		"field=voices[6].name",
		"whitespace or control characters",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("catalog warning %q missing:\n%s", want, logs)
		}
	}
}

// TestLintEngineCatalog_EmptyCatalogsWarn: ADR-0014 requires non-empty
// language and voice catalogs; empty ones are reported.
func TestLintEngineCatalog_EmptyCatalogsWarn(t *testing.T) {
	logger, buf := captureLogger()
	cat := &enginehost.Catalog{
		Info: &enginev1.EngineInfo{
			Name:            "eng",
			ProtocolVersion: enginev1.ProtocolVersion,
			ProtocolMinor:   enginev1.ProtocolMinor,
			DefaultFormat:   enginev1.PCMFormat_PCM_S16LE,
		},
	}
	if issues := lintEngineCatalog("eng", cat, logger); len(issues) != 0 {
		t.Fatalf("empty catalogs must be warnings, got fatal issues %v", issues)
	}
	logs := buf.String()
	for _, want := range []string{
		"field=languages",
		"at least one language is required",
		"field=voices",
		"at least one voice is required",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("empty-catalog warning %q missing:\n%s", want, logs)
		}
	}
}

// TestLintEngineCatalog_FatalDefaultMembership: plugin defaults absent from the
// catalogue remain fatal lint issues (CLI ERROR policy).
func TestLintEngineCatalog_FatalDefaultMembership(t *testing.T) {
	logger, buf := captureLogger()
	cat := validLintCatalog()
	cat.Info.DefaultVoice = "ghost"
	cat.Info.DefaultLanguage = "fr-FR"
	issues := lintEngineCatalog("eng", cat, logger)
	if len(issues) != 2 {
		t.Fatalf("fatal issues = %v, want 2 default membership issues", issues)
	}
	joined := strings.Join(issues, "\n")
	for _, want := range []string{
		`plugin default_voice="ghost" is not present in the engine's voice catalogue`,
		`plugin default_language="fr-FR" is not present in the engine's language catalogue`,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("fatal issue %q missing from %v", want, issues)
		}
	}
	if logs := buf.String(); logs != "" {
		t.Fatalf("fatal default membership issues must not also warn:\n%s", logs)
	}
}
