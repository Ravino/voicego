package config

import (
	"errors"
	"strings"
	"testing"
)

func TestLoad_EngineV2OutputModuleParsed(t *testing.T) {
	pcfg := writePluginCfg(t)
	root := writeRootText(t, `
[server]
socket = "/tmp/voicego-output-module.sock"

[defaults]
engine        = "espeak-ng"
language      = "und"
voice         = "null"
output_module = "auto"

[engines]

[[engines.engine]]
name          = "espeak-ng"
enabled       = true
config        = "`+pcfg+`"
output_module = "auto"

[[engines.engine]]
name          = "piper"
enabled       = true
config        = "`+pcfg+`"
output_module = "null"
`)
	loaded, err := Load(t.Context(), root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(loaded.Root.Engines.Engine) != 2 {
		t.Fatalf("engines = %d, want 2", len(loaded.Root.Engines.Engine))
	}
	if got := loaded.Root.Engines.Engine[0].OutputModule; got != OutputModuleAuto {
		t.Errorf("engines.engine[0].output_module = %q, want %q", got, OutputModuleAuto)
	}
	if got := loaded.Root.Engines.Engine[1].OutputModule; got != "null" {
		t.Errorf("engines.engine[1].output_module = %q, want \"null\"", got)
	}
	if err := Validate(t.Context(), loaded, nil, nil, nil); err != nil {
		t.Fatalf("Validate auto defaults + overrides: %v", err)
	}
}

func TestValidate_OutputModuleOverrides(t *testing.T) {
	t.Run("unknown engine override rejected", func(t *testing.T) {
		loaded := loadFixtureWithEnginesV2(t)
		loaded.Root.Engines.Engine[1].OutputModule = "phantom"
		err := Validate(t.Context(), loaded, nil, nil, nil)
		if err == nil {
			t.Fatal("Validate accepted unknown engine output_module")
		}
		var cfgErr *ConfigError
		if !errors.As(err, &cfgErr) {
			t.Fatalf("not *ConfigError: %v", err)
		}
		if !hasFieldPath(cfgErr, "engines.engine[1].output_module") {
			t.Fatalf("missing engines.engine[1].output_module; fields=%+v", cfgErr.Fields)
		}
		msg := fieldMsgFor(cfgErr, "engines.engine[1].output_module")
		if !strings.Contains(msg, `sink "phantom" not in registry`) {
			t.Errorf("msg = %q, want sink-not-in-registry", msg)
		}
		if !strings.Contains(msg, "loaded: null") {
			t.Errorf("msg = %q, want loaded list", msg)
		}
	})

	t.Run("disabled engine override still validated", func(t *testing.T) {
		loaded := loadFixtureWithEnginesV2(t)
		loaded.Root.Engines.Engine[3].OutputModule = "phantom" // disabled espeak entry
		err := Validate(t.Context(), loaded, nil, nil, nil)
		if err == nil {
			t.Fatal("Validate accepted unknown override on disabled engine")
		}
		var cfgErr *ConfigError
		if !errors.As(err, &cfgErr) {
			t.Fatalf("not *ConfigError: %v", err)
		}
		if !hasFieldPath(cfgErr, "engines.engine[3].output_module") {
			t.Fatalf("missing engines.engine[3].output_module; fields=%+v", cfgErr.Fields)
		}
	})

	t.Run("auto engine override accepted", func(t *testing.T) {
		loaded := loadFixtureWithEnginesV2(t)
		loaded.Root.Engines.Engine[0].OutputModule = OutputModuleAuto
		loaded.Root.Engines.Engine[1].OutputModule = "null"
		if err := Validate(t.Context(), loaded, nil, nil, nil); err != nil {
			t.Fatalf("Validate: %v", err)
		}
	})

	t.Run("defaults auto accepted with loaded output", func(t *testing.T) {
		loaded := loadFixtureWithEnginesV2(t)
		loaded.Root.Defaults.OutputModule = OutputModuleAuto
		if err := Validate(t.Context(), loaded, nil, nil, nil); err != nil {
			t.Fatalf("Validate defaults auto: %v", err)
		}
	})

	t.Run("defaults auto rejected with no loaded output", func(t *testing.T) {
		loaded := loadFixtureWithEnginesV2(t)
		loaded.Root.Defaults.OutputModule = OutputModuleAuto
		loaded.Outputs = nil
		loaded.Engines = nil
		loaded.EngineBytes = nil
		err := Validate(t.Context(), loaded, nil, nil, nil)
		if err == nil {
			t.Fatal("Validate accepted auto with zero loaded outputs")
		}
		var cfgErr *ConfigError
		if !errors.As(err, &cfgErr) {
			t.Fatalf("not *ConfigError: %v", err)
		}
		if !hasFieldPath(cfgErr, "defaults.output_module") {
			t.Fatalf("missing defaults.output_module; fields=%+v", cfgErr.Fields)
		}
		if msg := fieldMsgFor(cfgErr, "defaults.output_module"); !strings.Contains(msg, "requires at least one loaded output") {
			t.Errorf("msg = %q", msg)
		}
	})

	t.Run("unknown defaults lists loaded sinks", func(t *testing.T) {
		loaded := loadFixtureWithEnginesV2(t)
		loaded.Root.Defaults.OutputModule = "phantom"
		err := Validate(t.Context(), loaded, nil, nil, nil)
		if err == nil {
			t.Fatal("Validate accepted unknown defaults.output_module")
		}
		var cfgErr *ConfigError
		if !errors.As(err, &cfgErr) {
			t.Fatalf("not *ConfigError: %v", err)
		}
		msg := fieldMsgFor(cfgErr, "defaults.output_module")
		if !strings.Contains(msg, `sink "phantom" not in registry (loaded: null)`) {
			t.Errorf("msg = %q", msg)
		}
	})

	t.Run("legacy include.speech override validated", func(t *testing.T) {
		loaded := loadFixture(t)
		loaded.Engines[0].OutputModule = "phantom"
		engines, sinks := makeRegistries(t)
		sinks["alsa"] = nil
		err := Validate(t.Context(), loaded, engines, sinks, nil)
		if err == nil {
			t.Fatal("Validate accepted unknown include.speech output_module")
		}
		var cfgErr *ConfigError
		if !errors.As(err, &cfgErr) {
			t.Fatalf("not *ConfigError: %v", err)
		}
		if !hasFieldPath(cfgErr, "include.speech[0].output_module") {
			t.Fatalf("missing include.speech[0].output_module; fields=%+v", cfgErr.Fields)
		}
	})

	t.Run("legacy include.speech auto accepted", func(t *testing.T) {
		loaded := loadFixture(t)
		loaded.Engines[0].OutputModule = OutputModuleAuto
		engines, sinks := makeRegistries(t)
		sinks["alsa"] = nil
		if err := Validate(t.Context(), loaded, engines, sinks, nil); err != nil {
			t.Fatalf("Validate: %v", err)
		}
	})
}

func TestValidateSinkRef(t *testing.T) {
	loaded := map[string]struct{}{"null": {}, "alsa": {}}
	if err := ValidateSinkRef("null", loaded); err != nil {
		t.Errorf("known sink rejected: %v", err)
	}
	if err := ValidateSinkRef(OutputModuleAuto, loaded); err != nil {
		t.Errorf("auto rejected with loaded sinks: %v", err)
	}
	if err := ValidateSinkRef(OutputModuleAuto, nil); err == nil {
		t.Error("auto accepted with no loaded sinks")
	}
	err := ValidateSinkRef("phantom", loaded)
	if err == nil {
		t.Fatal("unknown sink accepted")
	}
	want := `sink "phantom" not in registry (loaded: alsa, null)`
	if err.Error() != want {
		t.Errorf("error = %q, want %q", err.Error(), want)
	}
}
