package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"voicego/internal/config"
	enginehost "voicego/internal/plugin"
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
	rootPath string
}

type lintFixtureOpts struct {
	engineName      string
	engineTOMLBody  string // "" → no per-engine config file written
	defEngine       string // [defaults].engine
	defOutputModule string // [defaults].output_module
}

// setupLintFixture lays a minimal stub-backed voicegod.toml + null sink
// config in tmp dirs (one per test, t.TempDir takes care of cleanup) and
// returns the path to the root TOML. Reuses pluginDirFor + writeStubTOML
// from integration_stub_test.go (same package).
func setupLintFixture(t *testing.T, opts lintFixtureOpts) lintFixture {
	t.Helper()

	pluginDir := pluginDirFor(t, stubEngineSpec{
		name: opts.engineName,
		load: enginehost.LoadEager,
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
	b.WriteString("path = \"" + filepath.Join(rootDir, "voicego.sock") + "\"\n\n")
	b.WriteString("[defaults]\n")
	b.WriteString("engine = \"" + opts.defEngine + "\"\n")
	b.WriteString("language = \"en\"\n")
	b.WriteString("voice = \"default\"\n")
	b.WriteString("output_module = \"" + opts.defOutputModule + "\"\n\n")
	b.WriteString("[engines]\n")
	b.WriteString("plugin_dir = \"" + pluginDir + "\"\n\n")
	b.WriteString("[[engines.engine]]\n")
	b.WriteString("name = \"" + opts.engineName + "\"\n")
	b.WriteString("enabled = true\n")
	b.WriteString("load = \"eager\"\n")
	b.WriteString("config = \"" + engineCfgPath + "\"\n")
	b.WriteString("\n[[include.output]]\n")
	b.WriteString("path = \"" + sinkPath + "\"\n")

	rootPath := filepath.Join(rootDir, "voicegod.toml")
	if err := os.WriteFile(rootPath, []byte(b.String()), 0o600); err != nil {
		t.Fatalf("write root toml: %v", err)
	}
	return lintFixture{rootPath: rootPath}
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
path = "` + filepath.Join(rootDir, "voicego.sock") + `"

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
