package config

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"voicego/internal/engine"
	"voicego/internal/sink"
	nullsink "voicego/plugins/output/null"
	nullengine "voicego/plugins/speech/null"
)

// makeRegistries returns the engine + sink maps used by every validate
// test: the "null" engine (from plugins/speech/null) and the "null" sink
// (from plugins/output/null). Tests that need to break a specific
// membership check derive from these and mutate.
func makeRegistries(t *testing.T) (map[string]engine.Engine, map[string]sink.Plugin) {
	t.Helper()
	eng, err := nullengine.New(engine.EngineConfig{Name: "null"}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("null engine New: %v", err)
	}
	return map[string]engine.Engine{"null": eng}, map[string]sink.Plugin{"null": &nullsink.Plugin{}}
}

// loadFixture loads a fresh Loaded out of the round-trip fixture chain so
// each validate test gets its own mutable copy.
func loadFixture(t *testing.T) *Loaded {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1000")
	enginePath := fixture(t, "engine-null.toml")
	outputPath := fixture(t, "output-null.toml")
	root := writeRoot(t, enginePath, outputPath)
	loaded, err := Load(t.Context(), root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return loaded
}

// loadFixtureWithAlsa returns a Loaded that includes both the null engine
// config and an output-alsa config, used by the ALSA-required tests.
func loadFixtureWithAlsa(t *testing.T) *Loaded {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1000")
	enginePath := fixture(t, "engine-null.toml")
	outputNullPath := fixture(t, "output-null.toml")
	outputAlsaPath := fixture(t, "output-alsa.toml")

	raw, err := os.ReadFile(filepath.Join("testdata", "root-minimal.toml"))
	if err != nil {
		t.Fatalf("read root: %v", err)
	}
	text := strings.ReplaceAll(string(raw), "ENGINE_NULL_PATH", enginePath)
	text = strings.ReplaceAll(text, "OUTPUT_NULL_PATH", outputNullPath)
	text += "\n[[include.output]]\npath = \"" + outputAlsaPath + "\"\n"
	dst := filepath.Join(t.TempDir(), "voicego.toml")
	if err := os.WriteFile(dst, []byte(text), 0o600); err != nil {
		t.Fatalf("write root: %v", err)
	}
	loaded, err := Load(t.Context(), dst)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return loaded
}

func TestValidate_HappyPath(t *testing.T) {
	loaded := loadFixture(t)
	engines, sinks := makeRegistries(t)
	sinks["alsa"] = &nullsink.Plugin{} // satisfy ALSA-always-loaded
	if err := Validate(t.Context(), loaded, engines, sinks, nil); err != nil {
		t.Errorf("Validate happy path: %v", err)
	}
}

func TestValidate_FailureModes(t *testing.T) {
	type mutator func(t *testing.T, loaded *Loaded, engines map[string]engine.Engine, sinks map[string]sink.Plugin)

	cases := []struct {
		name     string
		mutate   mutator
		wantPath string
		wantSub  string
	}{
		{
			// With the compat-alias, an empty UNIX socket path now surfaces
			// on the synthesised transports.unix.path, not server.socket.
			name: "empty unix transport path",
			mutate: func(t *testing.T, loaded *Loaded, engines map[string]engine.Engine, sinks map[string]sink.Plugin) {
				loaded.Root.Transports.Unix.Path = ""
			},
			wantPath: "transports.unix.path",
		},
		{
			// No transport enabled at all is a fatal config error.
			name: "no transport enabled",
			mutate: func(t *testing.T, loaded *Loaded, engines map[string]engine.Engine, sinks map[string]sink.Plugin) {
				loaded.Root.Transports.Unix.Enabled = false
				loaded.Root.Transports.TCP.Enabled = false
			},
			wantPath: "transports",
		},
		{
			// TCP enabled without a host is fatal.
			name: "tcp enabled missing host",
			mutate: func(t *testing.T, loaded *Loaded, engines map[string]engine.Engine, sinks map[string]sink.Plugin) {
				loaded.Root.Transports.TCP.Enabled = true
				loaded.Root.Transports.TCP.Port = 6560
				loaded.Root.Transports.TCP.Host = ""
			},
			wantPath: "transports.tcp.host",
		},
		{
			// TCP enabled with an out-of-range port is fatal.
			name: "tcp enabled bad port",
			mutate: func(t *testing.T, loaded *Loaded, engines map[string]engine.Engine, sinks map[string]sink.Plugin) {
				loaded.Root.Transports.TCP.Enabled = true
				loaded.Root.Transports.TCP.Host = "127.0.0.1"
				loaded.Root.Transports.TCP.Port = 0
			},
			wantPath: "transports.tcp.port",
		},
		{
			name: "defaults.engine unknown",
			mutate: func(t *testing.T, loaded *Loaded, engines map[string]engine.Engine, sinks map[string]sink.Plugin) {
				loaded.Root.Defaults.Engine = "no-such-engine"
			},
			wantPath: "defaults.engine",
			wantSub:  "no-such-engine",
		},
		{
			name: "defaults.engine empty",
			mutate: func(t *testing.T, loaded *Loaded, engines map[string]engine.Engine, sinks map[string]sink.Plugin) {
				loaded.Root.Defaults.Engine = ""
			},
			wantPath: "defaults.engine",
		},
		{
			name: "defaults.output_module unknown",
			mutate: func(t *testing.T, loaded *Loaded, engines map[string]engine.Engine, sinks map[string]sink.Plugin) {
				loaded.Root.Defaults.OutputModule = "no-such-sink"
			},
			wantPath: "defaults.output_module",
		},
		{
			name: "defaults.output_module empty",
			mutate: func(t *testing.T, loaded *Loaded, engines map[string]engine.Engine, sinks map[string]sink.Plugin) {
				loaded.Root.Defaults.OutputModule = ""
			},
			wantPath: "defaults.output_module",
		},
		{
			name: "defaults.language unknown for engine",
			mutate: func(t *testing.T, loaded *Loaded, engines map[string]engine.Engine, sinks map[string]sink.Plugin) {
				loaded.Root.Defaults.Language = "xx-XX"
			},
			wantPath: "defaults.language",
		},
		{
			name: "defaults.voice unknown for engine",
			mutate: func(t *testing.T, loaded *Loaded, engines map[string]engine.Engine, sinks map[string]sink.Plugin) {
				loaded.Root.Defaults.Voice = "no-such-voice"
			},
			wantPath: "defaults.voice",
		},
		{
			name: "duplicate engine names",
			mutate: func(t *testing.T, loaded *Loaded, engines map[string]engine.Engine, sinks map[string]sink.Plugin) {
				dup := loaded.Engines[0]
				loaded.Engines = append(loaded.Engines, dup)
				loaded.EngineBytes = append(loaded.EngineBytes, loaded.EngineBytes[0])
			},
			wantPath: "include.speech[1].name",
			wantSub:  "duplicate",
		},
		{
			name: "duplicate sink names",
			mutate: func(t *testing.T, loaded *Loaded, engines map[string]engine.Engine, sinks map[string]sink.Plugin) {
				dup := loaded.Outputs[0]
				loaded.Outputs = append(loaded.Outputs, dup)
				loaded.OutputBytes = append(loaded.OutputBytes, loaded.OutputBytes[0])
			},
			wantPath: "include.output[1].name",
			wantSub:  "duplicate",
		},
		{
			name: "empty engine name in loaded list",
			mutate: func(t *testing.T, loaded *Loaded, engines map[string]engine.Engine, sinks map[string]sink.Plugin) {
				loaded.Engines[0].Name = ""
			},
			wantPath: "include.speech[0].name",
		},
		{
			name: "empty sink name in loaded list",
			mutate: func(t *testing.T, loaded *Loaded, engines map[string]engine.Engine, sinks map[string]sink.Plugin) {
				loaded.Outputs[0].Name = ""
			},
			wantPath: "include.output[0].name",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			loaded := loadFixture(t)
			engines, sinks := makeRegistries(t)
			// Inject an "alsa" entry into the sink registry so every
			// non-ALSA failure mode does NOT also trip the ALSA-required
			// check. ALSA-required has its own dedicated test below.
			sinks["alsa"] = &nullsink.Plugin{}
			tc.mutate(t, loaded, engines, sinks)
			err := Validate(t.Context(), loaded, engines, sinks, nil)
			if err == nil {
				t.Fatalf("expected error, got nil")
			}
			if !errors.Is(err, ErrConfigInvalid) {
				t.Errorf("errors.Is(ErrConfigInvalid) = false; err = %v", err)
			}
			var cfgErr *ConfigError
			if !errors.As(err, &cfgErr) {
				t.Fatalf("errors.As(*ConfigError) failed; err = %v", err)
			}
			if !hasFieldPath(cfgErr, tc.wantPath) {
				t.Errorf("ConfigError missing path %q; got fields = %+v", tc.wantPath, cfgErr.Fields)
			}
			if tc.wantSub != "" && !strings.Contains(cfgErr.Error(), tc.wantSub) {
				t.Errorf("ConfigError missing substring %q; got %v", tc.wantSub, cfgErr.Error())
			}
		})
	}
}

func TestValidate_ALSARequired_FatalWhenMissing(t *testing.T) {
	loaded := loadFixture(t) // includes only "null" output
	engines, sinks := makeRegistries(t)
	// sinks map does NOT have "alsa", and loaded.Outputs lacks it too.
	err := Validate(t.Context(), loaded, engines, sinks, nil)
	if err == nil {
		t.Fatal("expected ALSA-missing failure")
	}
	var cfgErr *ConfigError
	if !errors.As(err, &cfgErr) {
		t.Fatalf("errors.As(*ConfigError) failed; err = %v", err)
	}
	if !hasFieldPath(cfgErr, "include.output") {
		t.Errorf("expected include.output field error; got fields = %+v", cfgErr.Fields)
	}
	if !strings.Contains(cfgErr.Error(), "alsa") {
		t.Errorf("expected 'alsa' in error; got %v", cfgErr.Error())
	}
}

func TestValidate_ALSARequired_SatisfiedByInclude(t *testing.T) {
	loaded := loadFixtureWithAlsa(t)
	engines, sinks := makeRegistries(t)
	// sinks map still lacks "alsa", but the loaded include list has it.
	if err := Validate(t.Context(), loaded, engines, sinks, nil); err != nil {
		t.Errorf("ALSA-via-include should satisfy: %v", err)
	}
}

func TestValidate_ALSARequired_SatisfiedByRegistry(t *testing.T) {
	loaded := loadFixture(t)
	engines, sinks := makeRegistries(t)
	sinks["alsa"] = &nullsink.Plugin{}
	if err := Validate(t.Context(), loaded, engines, sinks, nil); err != nil {
		t.Errorf("ALSA-via-registry should satisfy: %v", err)
	}
}

func TestValidate_Aggregation(t *testing.T) {
	loaded := loadFixture(t)
	engines, sinks := makeRegistries(t)
	sinks["alsa"] = &nullsink.Plugin{} // isolate aggregation from ALSA check

	// Inject three independent failures.
	loaded.Root.Transports.Unix.Path = ""         // transports.unix.path
	loaded.Root.Defaults.Engine = "no-engine"     // defaults.engine
	loaded.Root.Defaults.OutputModule = "no-sink" // defaults.output_module

	err := Validate(t.Context(), loaded, engines, sinks, nil)
	if err == nil {
		t.Fatal("expected aggregated error")
	}
	var cfgErr *ConfigError
	if !errors.As(err, &cfgErr) {
		t.Fatalf("errors.As failed; err = %v", err)
	}
	if got := len(cfgErr.Fields); got != 3 {
		t.Errorf("expected 3 aggregated field errors, got %d (%+v)", got, cfgErr.Fields)
	}
}

func TestValidate_NilLoaded(t *testing.T) {
	err := Validate(t.Context(), nil, nil, nil, nil)
	if err == nil {
		t.Fatal("expected error for nil Loaded")
	}
}

func TestValidate_LoggerNil(t *testing.T) {
	loaded := loadFixture(t)
	engines, sinks := makeRegistries(t)
	sinks["alsa"] = &nullsink.Plugin{}
	// Validate must not panic when logger is nil and an engine-query
	// failure path is exercised.
	if err := Validate(t.Context(), loaded, engines, sinks, nil); err != nil {
		t.Errorf("nil-logger Validate happy path: %v", err)
	}
}

func TestValidate_DiscardLoggerExplicit(t *testing.T) {
	loaded := loadFixture(t)
	engines, sinks := makeRegistries(t)
	sinks["alsa"] = &nullsink.Plugin{}
	logger := slog.New(slog.DiscardHandler)
	if err := Validate(t.Context(), loaded, engines, sinks, logger); err != nil {
		t.Errorf("discard-logger Validate happy path: %v", err)
	}
}

// hasFieldPath returns whether any FieldError in the aggregate matches path.
func hasFieldPath(cfgErr *ConfigError, path string) bool {
	for _, f := range cfgErr.Fields {
		if f.Path == path {
			return true
		}
	}
	return false
}

// fieldMsgFor returns the first FieldError msg whose Path matches, or "".
func fieldMsgFor(cfgErr *ConfigError, path string) string {
	for _, f := range cfgErr.Fields {
		if f.Path == path {
			return f.Msg
		}
	}
	return ""
}

// writePluginCfg writes a non-empty stub plugin TOML file into a fresh
// temp file so validateEnginesV2 can confirm it is readable. The contents
// are deliberately opaque — voicegod never parses a plugin config.
func writePluginCfg(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "plugin.toml")
	if err := os.WriteFile(p, []byte("# stub plugin config\n"), 0o600); err != nil {
		t.Fatalf("write plugin cfg: %v", err)
	}
	return p
}

// loadFixtureWithEnginesV2 returns a Loaded that has BOTH the legacy
// in-process engine include AND a populated [engines] section pointing at the
// four real-fleet plugin names. Used by every Phase-4.11 validateEnginesV2
// test. Each plugin config file is freshly-written so the readability check
// succeeds by default; tests mutate one field at a time to provoke failures.
func loadFixtureWithEnginesV2(t *testing.T) *Loaded {
	t.Helper()
	loaded := loadFixture(t)
	pcfg := writePluginCfg(t) // shared across the four entries
	loaded.Root.Engines = EnginesSection{
		PluginDir: "/usr/libexec/voicego",
		Engine: []EngineV2Spec{
			{Name: "espeak-ng", Enabled: true, Load: LoadEagerToken, Config: pcfg, Validate: EngineValidateWarn},
			{Name: "rhvoice", Enabled: true, Load: LoadEagerToken, Config: pcfg},
			{Name: "piper", Enabled: true, Load: LoadLazyToken, Config: pcfg},
			{Name: "espeak", Enabled: false, Load: LoadEagerToken, Config: "/no/such/path/that/exists.toml"},
		},
	}
	// In v2 mode defaults.engine is resolved against [[engines.engine]], not the
	// in-process registry. Point defaults.engine at espeak-ng (the latency-tier
	// default the 4-engine fleet positions per the 4.10 rollout).
	loaded.Root.Defaults.Engine = "espeak-ng"
	return loaded
}

func TestValidate_EnginesV2_HappyPath(t *testing.T) {
	loaded := loadFixtureWithEnginesV2(t)
	engines, sinks := makeRegistries(t)
	sinks["alsa"] = &nullsink.Plugin{}
	if err := Validate(t.Context(), loaded, engines, sinks, nil); err != nil {
		t.Errorf("v2 happy path: %v", err)
	}
}

func TestValidate_EnginesV2_FailureModes(t *testing.T) {
	type mutator func(t *testing.T, loaded *Loaded)

	cases := []struct {
		name     string
		mutate   mutator
		wantPath string
		wantSub  string
	}{
		{
			name: "entry with empty name",
			mutate: func(t *testing.T, loaded *Loaded) {
				loaded.Root.Engines.Engine[0].Name = ""
			},
			wantPath: "engines.engine[0].name",
		},
		{
			name: "duplicate engine name",
			mutate: func(t *testing.T, loaded *Loaded) {
				loaded.Root.Engines.Engine[1].Name = "espeak-ng"
			},
			wantPath: "engines.engine[1].name",
			wantSub:  "duplicate",
		},
		{
			name: "invalid load token",
			mutate: func(t *testing.T, loaded *Loaded) {
				loaded.Root.Engines.Engine[0].Load = "asap"
			},
			wantPath: "engines.engine[0].load",
			wantSub:  "asap",
		},
		{
			name: "invalid validate token",
			mutate: func(t *testing.T, loaded *Loaded) {
				loaded.Root.Engines.Engine[0].Validate = "pedantic"
			},
			wantPath: "engines.engine[0].validate",
			wantSub:  "pedantic",
		},
		{
			name: "invalid engine name characters",
			mutate: func(t *testing.T, loaded *Loaded) {
				loaded.Root.Engines.Engine[0].Name = "bad name"
			},
			wantPath: "engines.engine[0].name",
			wantSub:  "invalid engine name",
		},
		{
			name: "invalid engine name leading dash",
			mutate: func(t *testing.T, loaded *Loaded) {
				loaded.Root.Engines.Engine[0].Name = "-bad"
			},
			wantPath: "engines.engine[0].name",
			wantSub:  "invalid engine name",
		},
		{
			name: "enabled entry config path is a directory",
			mutate: func(t *testing.T, loaded *Loaded) {
				loaded.Root.Engines.Engine[0].Config = t.TempDir()
			},
			wantPath: "engines.engine[0].config",
			wantSub:  "not a regular file",
		},
		{
			name: "enabled entry config file unreadable",
			mutate: func(t *testing.T, loaded *Loaded) {
				loaded.Root.Engines.Engine[0].Config = "/no/such/path/voicego-engines-fixture-missing.toml"
			},
			wantPath: "engines.engine[0].config",
			wantSub:  "unreadable",
		},
		{
			name: "defaults.engine resolves to disabled entry",
			mutate: func(t *testing.T, loaded *Loaded) {
				// espeak is enabled=false in the fixture; aim defaults at it.
				loaded.Root.Defaults.Engine = "espeak"
			},
			wantPath: "defaults.engine",
			wantSub:  "not an enabled",
		},
		{
			name: "defaults.engine unknown in [engines]",
			mutate: func(t *testing.T, loaded *Loaded) {
				loaded.Root.Defaults.Engine = "festival"
			},
			wantPath: "defaults.engine",
			wantSub:  "not an enabled",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			loaded := loadFixtureWithEnginesV2(t)
			engines, sinks := makeRegistries(t)
			sinks["alsa"] = &nullsink.Plugin{}
			tc.mutate(t, loaded)
			err := Validate(t.Context(), loaded, engines, sinks, nil)
			if err == nil {
				t.Fatalf("expected error, got nil")
			}
			if !errors.Is(err, ErrConfigInvalid) {
				t.Errorf("errors.Is(ErrConfigInvalid) = false; err = %v", err)
			}
			var cfgErr *ConfigError
			if !errors.As(err, &cfgErr) {
				t.Fatalf("errors.As(*ConfigError) failed; err = %v", err)
			}
			if !hasFieldPath(cfgErr, tc.wantPath) {
				t.Errorf("ConfigError missing path %q; got fields = %+v", tc.wantPath, cfgErr.Fields)
			}
			if tc.wantSub != "" {
				msg := fieldMsgFor(cfgErr, tc.wantPath)
				if !strings.Contains(msg, tc.wantSub) {
					// Fall back to full error string so the contributor sees the
					// actual contents.
					if !strings.Contains(cfgErr.Error(), tc.wantSub) {
						t.Errorf("ConfigError missing substring %q; got %v", tc.wantSub, cfgErr.Error())
					}
				}
			}
		})
	}
}

// TestValidate_EnginesV2_OptionalPluginDirAndConfig: ADR-0007 §2.6 makes
// plugin_dir and per-engine config optional (backward compatible).
func TestValidate_EnginesV2_OptionalPluginDirAndConfig(t *testing.T) {
	loaded := loadFixtureWithEnginesV2(t)
	loaded.Root.Engines.PluginDir = ""
	loaded.Root.Engines.Engine[0].Config = ""
	engines, sinks := makeRegistries(t)
	sinks["alsa"] = &nullsink.Plugin{}
	if err := Validate(t.Context(), loaded, engines, sinks, nil); err != nil {
		t.Errorf("optional plugin_dir/config should validate: %v", err)
	}
}

// TestValidate_EnginesV2_DisabledEntryConfigNotRequired confirms an
// enabled=false entry does NOT require its config file to exist: the operator
// has deliberately turned it off and may have removed the file alongside.
func TestValidate_EnginesV2_DisabledEntryConfigNotRequired(t *testing.T) {
	loaded := loadFixtureWithEnginesV2(t)
	// The fixture's classic-espeak entry is already enabled=false with a
	// non-existent config path. Happy-path Validate confirms that path is
	// silently ignored.
	engines, sinks := makeRegistries(t)
	sinks["alsa"] = &nullsink.Plugin{}
	if err := Validate(t.Context(), loaded, engines, sinks, nil); err != nil {
		t.Errorf("disabled entry with missing config must not fail: %v", err)
	}
}

// TestValidate_EnginesV2_EmptySectionFallsBackToLegacy confirms an absent
// [engines] section preserves the legacy default-engine check (against the
// in-process registry) so the Phase-1/2 tests + harness keep passing.
func TestValidate_EnginesV2_EmptySectionFallsBackToLegacy(t *testing.T) {
	loaded := loadFixture(t) // no [engines] populated
	engines, sinks := makeRegistries(t)
	sinks["alsa"] = &nullsink.Plugin{}
	if err := Validate(t.Context(), loaded, engines, sinks, nil); err != nil {
		t.Errorf("legacy path validate: %v", err)
	}
}

// TestValidate_ShippedFullFleetSample loads the operator-target
// voicego.toml.example (with [[include.output]] + per-engine config paths
// rewritten to a fixture-backed temp dir so the existence checks succeed) and
// confirms Validate accepts it. This is the operator-acceptance test for the
// 4.11 config model: the shipped sample is valid as-shipped.
func TestValidate_ShippedFullFleetSample(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1000")
	src, err := os.ReadFile("../../configs/voicego.toml.example")
	if err != nil {
		t.Fatalf("read sample: %v", err)
	}
	outputPath := fixture(t, "output-null.toml")
	pcfg := writePluginCfg(t)
	text := strings.ReplaceAll(string(src), "/etc/voicego/outputs/alsa.toml", outputPath)
	// Re-point every per-engine config path at the same stub file. validateEnginesV2
	// only checks for readability — it never parses these.
	text = strings.ReplaceAll(text, "/etc/voicego/engines/espeak-ng.toml", pcfg)
	text = strings.ReplaceAll(text, "/etc/voicego/engines/rhvoice.toml", pcfg)
	text = strings.ReplaceAll(text, "/etc/voicego/engines/piper.toml", pcfg)
	// classic espeak is enabled=false → its config path is not checked even if
	// it stays as /etc/voicego/engines/espeak.toml. Rewrite it anyway for symmetry.
	text = strings.ReplaceAll(text, "/etc/voicego/engines/espeak.toml", pcfg)

	dst := filepath.Join(t.TempDir(), "voicego.toml")
	if err := os.WriteFile(dst, []byte(text), 0o600); err != nil {
		t.Fatalf("write rewritten sample: %v", err)
	}
	loaded, err := Load(t.Context(), dst)
	if err != nil {
		t.Fatalf("Load sample: %v", err)
	}
	// In v2 mode defaults.engine is resolved against [[engines.engine]] and the
	// in-process engine registry is irrelevant; the sink registry still needs
	// "alsa" (or an [[include.output]] for it — output-null.toml is shimmed in
	// with name="null" via the rewrite, but the sample's output_module="alsa"
	// expects the alsa sink). Provide alsa via the registry so the sample
	// validates without needing the real ALSA backend.
	_, sinks := makeRegistries(t)
	sinks["alsa"] = &nullsink.Plugin{}
	// Operator sample's defaults.output_module = "alsa"; the validator wants
	// the sink to resolve. Use the registry path (legacy compat).
	if err := Validate(t.Context(), loaded, nil, sinks, nil); err != nil {
		t.Errorf("shipped sample must Validate cleanly: %v", err)
	}
}

// TestLoad_EngineEnabledPresence confirms Load detects the explicit-vs-default
// of [[engines.engine]].enabled per array index — the contract Validate's
// disabled-config-skipping check depends on.
func TestLoad_EngineEnabledPresence(t *testing.T) {
	tmp := t.TempDir()
	pluginCfg := filepath.Join(tmp, "plugin.toml")
	if err := os.WriteFile(pluginCfg, []byte("# stub\n"), 0o600); err != nil {
		t.Fatalf("write plugin cfg: %v", err)
	}
	src := `
[server]
socket    = "/run/voicego.sock"
log_level = "info"

[defaults]
engine        = "a"
language      = "en"
voice         = "v"
output_module = "alsa"

[engines]
plugin_dir = "/usr/libexec/voicego"

[[engines.engine]]
name    = "a"
enabled = false
config  = "` + pluginCfg + `"

[[engines.engine]]
name   = "b"
config = "` + pluginCfg + `"

[[engines.engine]]
name    = "c"
enabled = true
config  = "` + pluginCfg + `"
`
	dst := filepath.Join(tmp, "voicego.toml")
	if err := os.WriteFile(dst, []byte(src), 0o600); err != nil {
		t.Fatalf("write root: %v", err)
	}
	loaded, err := Load(t.Context(), dst)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	got := loaded.Root.Engines.Engine
	if len(got) != 3 {
		t.Fatalf("got %d entries, want 3", len(got))
	}
	cases := []struct {
		idx        int
		wantEnab   bool
		wantSetTOM bool
	}{
		{0, false, true}, // explicit enabled=false
		{1, true, false}, // omitted → default true
		{2, true, true},  // explicit enabled=true
	}
	for _, c := range cases {
		if got[c.idx].Enabled != c.wantEnab {
			t.Errorf("entry[%d].Enabled = %v, want %v", c.idx, got[c.idx].Enabled, c.wantEnab)
		}
		if got[c.idx].EnabledSet != c.wantSetTOM {
			t.Errorf("entry[%d].EnabledSet = %v, want %v", c.idx, got[c.idx].EnabledSet, c.wantSetTOM)
		}
	}
}

// TestValidate_V2NilRegistries confirms Validate is usable from the v2 daemon
// startup path: nil legacy registries, defaults.engine resolved against the
// enabled [[engines.engine]] entries and defaults.output_module resolved
// against the loaded [[include.output]] files (NO ALSA requirement in v2).
func TestValidate_V2NilRegistries(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1000")
	pcfg := writePluginCfg(t)
	outPath := filepath.Join(t.TempDir(), "output-null.toml")
	if err := os.WriteFile(outPath, []byte("name = \"null\"\n"), 0o600); err != nil {
		t.Fatalf("write output config: %v", err)
	}
	rootTOML := `
[server]
log_level = "info"
queue_size = 64

[transports.unix]
enabled = true
path = "/run/user/1000/voicego.sock"

[ssip.limits]
max_connections = 100
max_connections_per_client = 5
max_frame_size = 1048576

[defaults]
engine = "espeak-ng"
language = "en"
voice = "en"
output_module = "null"

[engines]
plugin_dir = "/usr/libexec/voicego"

[[engines.engine]]
name = "espeak-ng"
enabled = true
load = "eager"
config = "` + pcfg + `"

[[include.output]]
path = "` + outPath + `"
`
	rootPath := filepath.Join(t.TempDir(), "voicego.toml")
	if err := os.WriteFile(rootPath, []byte(rootTOML), 0o600); err != nil {
		t.Fatalf("write root: %v", err)
	}
	loaded, err := Load(t.Context(), rootPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := Validate(t.Context(), loaded, nil, nil, nil); err != nil {
		t.Fatalf("Validate v2 nil registries: %v", err)
	}

	cases := []struct {
		name     string
		mutate   func(*Loaded)
		wantPath string
	}{
		{
			name: "max_frame_size over ceiling",
			mutate: func(l *Loaded) {
				l.Root.SSIP.Limits.MaxFrameSize = MaxFrameSizeCeiling + 1
			},
			wantPath: "ssip.limits.max_frame_size",
		},
		{
			name: "negative max_connections",
			mutate: func(l *Loaded) {
				l.Root.SSIP.Limits.MaxConnections = -1
			},
			wantPath: "ssip.limits.max_connections",
		},
		{
			name: "negative queue_size",
			mutate: func(l *Loaded) {
				l.Root.Server.QueueSize = -1
			},
			wantPath: "server.queue_size",
		},
		{
			name: "queue_size over ceiling",
			mutate: func(l *Loaded) {
				l.Root.Server.QueueSize = 1025
			},
			wantPath: "server.queue_size",
		},
		{
			name: "unknown default output module",
			mutate: func(l *Loaded) {
				l.Root.Defaults.OutputModule = "phantom"
			},
			wantPath: "defaults.output_module",
		},
		{
			name: "unknown default engine",
			mutate: func(l *Loaded) {
				l.Root.Defaults.Engine = "phantom"
			},
			wantPath: "defaults.engine",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cp, lerr := Load(t.Context(), rootPath)
			if lerr != nil {
				t.Fatalf("Load: %v", lerr)
			}
			tc.mutate(cp)
			verr := Validate(t.Context(), cp, nil, nil, nil)
			if verr == nil {
				t.Fatalf("Validate accepted invalid config")
			}
			var cfgErr *ConfigError
			if !errors.As(verr, &cfgErr) {
				t.Fatalf("errors.As(*ConfigError): %v", verr)
			}
			if !hasFieldPath(cfgErr, tc.wantPath) {
				t.Errorf("missing field path %q; got %+v", tc.wantPath, cfgErr.Fields)
			}
		})
	}

	// Boundary values accepted by ADR-0002: 0 selects the default 64 and the
	// explicit range is 1..1024.
	for _, q := range []int{0, 1, 64, 1024} {
		cp, lerr := Load(t.Context(), rootPath)
		if lerr != nil {
			t.Fatalf("Load: %v", lerr)
		}
		cp.Root.Server.QueueSize = q
		if verr := Validate(t.Context(), cp, nil, nil, nil); verr != nil {
			t.Errorf("queue_size=%d rejected: %v", q, verr)
		}
	}
}
