package main

import (
	"bytes"
	"strings"
	"testing"

	"voicego/internal/config"
)

func TestLint_OutputModuleAutoAccepted(t *testing.T) {
	t.Run("defaults auto", func(t *testing.T) {
		f := setupLintFixture(t, lintFixtureOpts{
			engineName:      "stubeng",
			defEngine:       "stubeng",
			defOutputModule: "auto",
		})
		if err := lintConfig(f.rootPath); err != nil {
			t.Fatalf("lintConfig rejected valid defaults auto: %v", err)
		}
	})

	t.Run("auto candidates logged through lint logger and lint path", func(t *testing.T) {
		// Guard the CLI logger level: the helper must emit INFO records.
		var buf bytes.Buffer
		newLintLogger(&buf).Info("probe-info")
		if !strings.Contains(buf.String(), "probe-info") {
			t.Fatalf("newLintLogger suppressed INFO output: %q", buf.String())
		}

		// Full lint path via captureLogger must report the filtered order.
		f := setupLintFixture(t, lintFixtureOpts{
			engineName:      "stubeng",
			defEngine:       "stubeng",
			defOutputModule: "auto",
		})
		logger, logs := captureLogger()
		if err := lintConfigWithLogger(f.rootPath, logger); err != nil {
			t.Fatalf("lintConfigWithLogger(clean fixture) = %v, want nil", err)
		}
		out := logs.String()
		if !strings.Contains(out, "output_module auto candidates") ||
			!strings.Contains(out, "source=defaults") ||
			!strings.Contains(out, "candidates=[null]") {
			t.Fatalf("auto candidate report missing from lint output:\n%s", out)
		}

		// Multi-sink order and engine override source.
		loaded := &config.Loaded{
			Root: config.Root{
				Defaults: config.DefaultsSection{OutputModule: config.OutputModuleAuto},
				Engines: config.EnginesSection{Engine: []config.EngineV2Spec{{
					Name:         "eng",
					Enabled:      true,
					OutputModule: config.OutputModuleAuto,
				}}},
			},
			Outputs: []config.Output{
				{Name: "jack2"}, {Name: "null"}, {Name: "alsa"}, {Name: "pipewire"},
			},
		}
		buf.Reset()
		lintReportAutoOutputModules(loaded, newLintLogger(&buf))
		out = buf.String()
		for _, want := range []string{
			"source=defaults",
			`candidates="[pipewire alsa jack2 null]"`,
			"source=engine:eng",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("auto report missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("engine override auto", func(t *testing.T) {
		f := setupLintFixture(t, lintFixtureOpts{
			engineName:      "stubeng",
			defEngine:       "stubeng",
			defOutputModule: "null",
			extraEngineTOML: "output_module = \"auto\"\n",
		})
		if err := lintConfig(f.rootPath); err != nil {
			t.Fatalf("lintConfig rejected valid engine auto override: %v", err)
		}
	})

	t.Run("unknown engine override rejected", func(t *testing.T) {
		f := setupLintFixture(t, lintFixtureOpts{
			engineName:      "stubeng",
			defEngine:       "stubeng",
			defOutputModule: "null",
			extraEngineTOML: "output_module = \"phantom\"\n",
		})
		if err := lintConfig(f.rootPath); err == nil {
			t.Fatal("lintConfig accepted unknown engine output_module override")
		}
	})
}
