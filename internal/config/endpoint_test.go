package config

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"voicego/internal/engine"
	"voicego/internal/sink"
)

func writeOutputFixture(t *testing.T, text string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "output.toml")
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatalf("write output fixture: %v", err)
	}
	return p
}

func TestLoad_OutputEndpointKeyAndExtra(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1000")
	outputPath := writeOutputFixture(t,
		"name = \"null\"\nendpoint = \"speakers\"\ndevice = \"hw:1\"\n")
	root := writeRoot(t, fixture(t, "engine-null.toml"), outputPath)
	loaded, err := Load(context.Background(), root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(loaded.Outputs) != 1 {
		t.Fatalf("len(Outputs) = %d", len(loaded.Outputs))
	}
	out := loaded.Outputs[0]
	if out.Name != "null" || out.Endpoint != "speakers" {
		t.Fatalf("Output = %+v", out)
	}
	if out.EndpointID() != "speakers" {
		t.Fatalf("EndpointID() = %q", out.EndpointID())
	}
	if _, ok := out.Extra["name"]; ok {
		t.Fatal("Extra contains schema key name")
	}
	if _, ok := out.Extra["endpoint"]; ok {
		t.Fatal("Extra contains schema key endpoint")
	}
	if got := out.Extra["device"]; got != "hw:1" {
		t.Fatalf("Extra[device] = %v", got)
	}
	if !strings.Contains(string(loaded.OutputBytes[0]), `endpoint = "speakers"`) {
		t.Fatal("raw output bytes lost endpoint key")
	}
}

func TestLoad_OutputEndpointDefaultsToName(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1000")
	root := writeRoot(t, fixture(t, "engine-null.toml"), fixture(t, "output-null.toml"))
	loaded, err := Load(context.Background(), root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := loaded.Outputs[0].EndpointID(); got != "null" {
		t.Fatalf("legacy EndpointID() = %q, want null", got)
	}
	if loaded.Outputs[0].Endpoint != "" {
		t.Fatalf("legacy Endpoint = %q, want empty", loaded.Outputs[0].Endpoint)
	}
}

func TestValidate_EndpointIDs(t *testing.T) {
	base := func(t *testing.T) (*Loaded, map[string]engine.Engine, map[string]sink.Plugin) {
		t.Helper()
		loaded := loadFixture(t)
		// The fixture's speech include references the legacy null sink; clear
		// it so each subtest controls every sink reference explicitly.
		for i := range loaded.Engines {
			loaded.Engines[i].OutputModule = ""
		}
		engines, sinks := makeRegistries(t)
		delete(sinks, "null") // require loaded outputs to supply sink refs
		delete(sinks, "alsa")
		return loaded, engines, sinks
	}

	t.Run("references endpoint id", func(t *testing.T) {
		loaded, engines, sinks := base(t)
		loaded.Outputs = []Output{{Name: "alsa", Endpoint: "speakers", Extra: map[string]any{}}}
		loaded.Root.Defaults.OutputModule = "speakers"
		if err := Validate(context.Background(), loaded, engines, sinks, nil); err != nil {
			t.Fatalf("Validate: %v", err)
		}
	})

	t.Run("auto accepted", func(t *testing.T) {
		loaded, engines, sinks := base(t)
		loaded.Outputs = []Output{{Name: "alsa", Endpoint: "speakers", Extra: map[string]any{}}}
		loaded.Root.Defaults.OutputModule = OutputModuleAuto
		if err := Validate(context.Background(), loaded, engines, sinks, nil); err != nil {
			t.Fatalf("Validate: %v", err)
		}
	})

	t.Run("custom endpoint id unknown ref", func(t *testing.T) {
		loaded, engines, sinks := base(t)
		loaded.Outputs = []Output{{Name: "alsa", Endpoint: "speakers", Extra: map[string]any{}}}
		loaded.Root.Defaults.OutputModule = "alsa" // backend kind is not the endpoint ID
		err := Validate(context.Background(), loaded, engines, sinks, nil)
		if err == nil || !strings.Contains(err.Error(), "defaults.output_module") {
			t.Fatalf("Validate err = %v, want defaults.output_module rejection", err)
		}
	})

	t.Run("reject auto endpoint id", func(t *testing.T) {
		loaded, engines, sinks := base(t)
		loaded.Outputs = []Output{
			{Name: "alsa", Endpoint: "speakers", Extra: map[string]any{}},
			{Name: "null", Endpoint: "auto", Extra: map[string]any{}},
		}
		loaded.Root.Defaults.OutputModule = "speakers"
		err := Validate(context.Background(), loaded, engines, sinks, nil)
		if err == nil || !strings.Contains(err.Error(), "include.output[1].endpoint") {
			t.Fatalf("Validate err = %v, want endpoint rejection", err)
		}
	})

	t.Run("reject invalid endpoint id", func(t *testing.T) {
		for _, id := range []string{"-bad", "has space", "slash/id", ""} {
			if id == "" {
				continue
			}
			loaded, engines, sinks := base(t)
			loaded.Outputs = []Output{
				{Name: "alsa", Endpoint: "speakers", Extra: map[string]any{}},
				{Name: "null", Endpoint: id, Extra: map[string]any{}},
			}
			loaded.Root.Defaults.OutputModule = "speakers"
			err := Validate(context.Background(), loaded, engines, sinks, nil)
			if err == nil || !strings.Contains(err.Error(), "include.output[1].endpoint") {
				t.Fatalf("endpoint %q: err = %v, want rejection", id, err)
			}
		}
	})

	t.Run("reject default name auto", func(t *testing.T) {
		loaded, engines, sinks := base(t)
		loaded.Outputs = []Output{
			{Name: "alsa", Endpoint: "speakers", Extra: map[string]any{}},
			{Name: "auto", Extra: map[string]any{}},
		}
		loaded.Root.Defaults.OutputModule = "speakers"
		err := Validate(context.Background(), loaded, engines, sinks, nil)
		if err == nil || !strings.Contains(err.Error(), "include.output[1].name") ||
			!strings.Contains(err.Error(), "must not be \"auto\"") {
			t.Fatalf("Validate err = %v, want default-name auto rejection", err)
		}
	})

	t.Run("reject default name invalid endpoint id", func(t *testing.T) {
		loaded, engines, sinks := base(t)
		loaded.Outputs = []Output{
			{Name: "alsa", Endpoint: "speakers", Extra: map[string]any{}},
			{Name: "bad id", Extra: map[string]any{}},
		}
		loaded.Root.Defaults.OutputModule = "speakers"
		err := Validate(context.Background(), loaded, engines, sinks, nil)
		if err == nil || !strings.Contains(err.Error(), "include.output[1].name") ||
			!strings.Contains(err.Error(), "invalid endpoint ID") {
			t.Fatalf("Validate err = %v, want default-name invalid ID rejection", err)
		}
	})

	t.Run("duplicate endpoint id", func(t *testing.T) {
		loaded, engines, sinks := base(t)
		loaded.Outputs = []Output{
			{Name: "null", Endpoint: "speakers", Extra: map[string]any{}},
			{Name: "null", Endpoint: "speakers", Extra: map[string]any{}},
		}
		loaded.Root.Defaults.OutputModule = "speakers"
		err := Validate(context.Background(), loaded, engines, sinks, nil)
		if err == nil || !strings.Contains(err.Error(), "include.output[1].endpoint") ||
			!strings.Contains(err.Error(), "duplicate endpoint ID") {
			t.Fatalf("Validate err = %v, want duplicate endpoint ID", err)
		}
	})

	t.Run("duplicate legacy name message", func(t *testing.T) {
		loaded, engines, sinks := base(t)
		loaded.Outputs = []Output{
			{Name: "null", Extra: map[string]any{}},
			{Name: "null", Extra: map[string]any{}},
		}
		loaded.Root.Defaults.OutputModule = "null"
		err := Validate(context.Background(), loaded, engines, sinks, nil)
		if err == nil || !strings.Contains(err.Error(), "include.output[1].name") ||
			!strings.Contains(err.Error(), "duplicate sink name") {
			t.Fatalf("Validate err = %v, want duplicate sink name", err)
		}
	})

	t.Run("same backend kind distinct endpoint ids", func(t *testing.T) {
		loaded, engines, sinks := base(t)
		loaded.Outputs = []Output{
			{Name: "alsa", Endpoint: "alsa-main", Extra: map[string]any{}},
			{Name: "alsa", Endpoint: "alsa-headset", Extra: map[string]any{}},
		}
		loaded.Root.Defaults.OutputModule = "alsa-headset"
		if err := Validate(context.Background(), loaded, engines, sinks, nil); err != nil {
			t.Fatalf("Validate: %v", err)
		}
	})

	t.Run("legacy name collision with other endpoint id", func(t *testing.T) {
		loaded, engines, sinks := base(t)
		// First endpoint is legacy (id = name null); second claims the same id.
		loaded.Outputs = []Output{
			{Name: "null", Extra: map[string]any{}},
			{Name: "alsa", Endpoint: "null", Extra: map[string]any{}},
		}
		loaded.Root.Defaults.OutputModule = "null"
		err := Validate(context.Background(), loaded, engines, sinks, nil)
		if err == nil || !strings.Contains(err.Error(), "duplicate endpoint ID") {
			t.Fatalf("Validate err = %v, want duplicate endpoint ID", err)
		}
	})
}

func TestValidate_LegacyAlsaSatisfiedByCustomEndpointID(t *testing.T) {
	loaded := loadFixture(t)
	for i := range loaded.Engines {
		loaded.Engines[i].OutputModule = ""
	}
	engines, sinks := makeRegistries(t)
	delete(sinks, "null")
	delete(sinks, "alsa")
	loaded.Outputs = []Output{{Name: "alsa", Endpoint: "alsa-speakers", Extra: map[string]any{}}}
	loaded.Root.Defaults.OutputModule = "alsa-speakers"
	if err := Validate(context.Background(), loaded, engines, sinks, nil); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}
