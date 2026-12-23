package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"voicego/internal/configedit"
	"voicego/internal/pluginmgr"
)

func mustNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("path %s exists (err=%v), want absent", path, err)
	}
}

// newCLICompatOnlyFixture builds a catalog with three host-compatible voice
// descriptors: recommended Russian Irina, Russian Irina2, and English John.
// The existing wave fixture adds host-incompatible assets; this one keeps
// selector intersections and option overrides free of compatibility noise.
func newCLICompatOnlyFixture(t *testing.T) (*cliWaveFixture, []pluginmgr.CatalogAssetDescriptor) {
	t.Helper()
	e := newPluginTestEnv(t)
	dir := filepath.Join(e.parent, "assets")
	archiveA := cliWriteAssetArchive(t, dir, "voice-irina", "1.0.0", "model-irina")
	archiveB := cliWriteAssetArchive(t, dir, "voice-irina2", "1.0.0", "model-irina2")
	archiveC := cliWriteAssetArchive(t, dir, "voice-john", "1.0.0", "model-john")
	base := cliServeAssets(t, dir)
	a := cliAssetDescriptor(t, "voice-irina", "1.0.0", archiveA, base+"/"+filepath.Base(archiveA), func(d *pluginmgr.CatalogAssetDescriptor) {
		d.Recommended = true
		d.DisplayName = "Russian Irina"
		d.Language = "ru"
		d.Voice = "irina"
	})
	b := cliAssetDescriptor(t, "voice-irina2", "1.0.0", archiveB, base+"/"+filepath.Base(archiveB), func(d *pluginmgr.CatalogAssetDescriptor) {
		d.DisplayName = "Russian Irina2"
		d.Language = "ru"
		d.Voice = "irina2"
	})
	c := cliAssetDescriptor(t, "voice-john", "1.0.0", archiveC, base+"/"+filepath.Base(archiveC), func(d *pluginmgr.CatalogAssetDescriptor) {
		d.DisplayName = "English John"
		d.Language = "en"
		d.Voice = "john"
	})
	bundle := cliAssetBundle(t, e, "1.0.0")
	index := e.catalog(cliAssetCatalog(t, e, map[string]string{"1.0.0": bundle},
		[]pluginmgr.CatalogAssetDescriptor{a, b, c}), true)
	return &cliWaveFixture{
		e: e, index: index, idxArgs: cliCatalogArgs(index, e), bundle: bundle,
		small: a, big: b, extra: c,
	}, []pluginmgr.CatalogAssetDescriptor{a, b, c}
}

func TestPluginInstallAssetDryRunNoWrites(t *testing.T) {
	for _, jsonMode := range []bool{false, true} {
		name := "human"
		if jsonMode {
			name = "json"
		}
		t.Run(name, func(t *testing.T) {
			f := newCLIWaveFixture(t, "voice = \"en\"\n")
			configPath := f.e.paths.EngineConfigPath("custom")
			before, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatalf("read config before: %v", err)
			}
			opts := f.e.baseOptions()
			opts.StdinTTY, opts.StdoutTTY = true, true
			opts.In = strings.NewReader("n\n")
			args := []string{
				"install", "custom", "--version", "1.0.0", "--no-check",
				"--no-reload", "--dry-run",
			}
			if jsonMode {
				args = append(args, "--json")
			}
			code, out, errOut := f.e.runOpts(opts, append(args, f.idxArgs...)...)
			if code != 0 || errOut != "" {
				t.Fatalf("dry-run install = code %d out %q err %q", code, out, errOut)
			}
			if strings.Contains(out, "Install recommended assets?") {
				t.Fatalf("dry-run prompted for recommended assets:\n%s", out)
			}
			if jsonMode {
				var res pluginmgr.OperationResult
				if err := json.Unmarshal([]byte(out), &res); err != nil {
					t.Fatalf("dry-run JSON: %v\n%s", err, out)
				}
				if !res.DryRun || res.Plan == nil {
					t.Fatalf("dry-run result missing dry_run/plan: %+v", res)
				}
				if len(res.Plan.Assets) != 1 || res.Plan.Assets[0].ID != "voice-small" {
					t.Fatalf("dry-run plan assets = %+v, want only voice-small", res.Plan.Assets)
				}
				if res.Plan.Assets[0].Action != "install" {
					t.Fatalf("dry-run plan action = %q, want install", res.Plan.Assets[0].Action)
				}
			} else {
				for _, want := range []string{"voice-small", "install"} {
					if !strings.Contains(out, want) {
						t.Fatalf("human dry-run output missing %q:\n%s", want, out)
					}
				}
			}
			after, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatalf("read config after: %v", err)
			}
			if string(before) != string(after) {
				t.Fatalf("dry-run modified config: before %q after %q", before, after)
			}
			mustNotExist(t, f.e.symlink("custom"))
			mustNotExist(t, f.e.ledgerPath("custom"))
			mustNotExist(t, pluginmgr.AssetLedgerPath(f.e.paths, "custom"))
			mustNotExist(t, f.e.paths.EngineDataDir("custom"))
		})
	}
}

func newCLIRequiredOptionFixture(t *testing.T) *cliWaveFixture {
	t.Helper()
	e := newPluginTestEnv(t)
	dir := filepath.Join(e.parent, "assets")
	archive := cliWriteAssetArchive(t, dir, "voice-small", "1.0.0", "model-small")
	base := cliServeAssets(t, dir)
	desc := cliAssetDescriptor(t, "voice-small", "1.0.0", archive, base+"/"+filepath.Base(archive), func(d *pluginmgr.CatalogAssetDescriptor) {
		d.Recommended = true
	})
	manifest := cliAssetManifest()
	kind := manifest.Kinds["voices"]
	kind.InstallOptions.Required = []string{"model_tag"}
	prop := kind.InstallOptions.Properties["model_tag"]
	prop.Default = nil
	kind.InstallOptions.Properties["model_tag"] = prop
	manifest.Kinds["voices"] = kind
	bundle, _ := e.bundle(pluginBundleSpec{
		Engine: "custom", Version: "1.0.0", Sign: true,
		Template: "voice = \"en\"\n",
		Schema:   cliAssetSchema(),
		Runtime: &pluginmgr.ManifestRuntime{Requirements: []pluginmgr.Requirement{{
			ID: "voices", Kind: "data_dir", ConfigKey: "data_path",
			ProvidedBy: []string{"system", "user", "catalog"},
		}}},
		Assets: manifest,
	})
	index := e.catalog(cliAssetCatalog(t, e, map[string]string{"1.0.0": bundle},
		[]pluginmgr.CatalogAssetDescriptor{desc}), true)
	return &cliWaveFixture{
		e: e, index: index, idxArgs: cliCatalogArgs(index, e), bundle: bundle, small: desc,
	}
}

func cliPreviewSeedValue(seeds []pluginmgr.AssetSeedView, key string) (any, bool) {
	for _, s := range seeds {
		if s.RuntimeKey == key {
			return s.Value, true
		}
	}
	return nil, false
}

func assertCLIDryRunNoWrites(t *testing.T, e *pluginTestEnv) {
	t.Helper()
	mustNotExist(t, e.symlink("custom"))
	mustNotExist(t, e.ledgerPath("custom"))
	mustNotExist(t, pluginmgr.AssetLedgerPath(e.paths, "custom"))
	mustNotExist(t, e.paths.EngineDataDir("custom"))
	mustNotExist(t, e.paths.EngineConfigPath("custom"))
}

func TestPluginInstallDryRunPreviewOptionsAndSeeds(t *testing.T) {
	t.Run("json_override", func(t *testing.T) {
		f, _ := newCLICompatOnlyFixture(t)
		code, out, errOut := f.e.run(append([]string{
			"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload",
			"--dry-run", "--recommended", "--install-option", "model_tag=large", "--json",
		}, f.idxArgs...)...)
		if code != 0 || errOut != "" {
			t.Fatalf("dry-run override = code %d out %q err %q", code, out, errOut)
		}
		var res pluginmgr.OperationResult
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			t.Fatalf("dry-run JSON: %v\n%s", err, out)
		}
		if !res.DryRun || res.Plan == nil || res.Changed {
			t.Fatalf("dry-run result = %+v, want dry_run plan and unchanged", res)
		}
		if len(res.Plan.Assets) != 1 || res.Plan.Assets[0].ID != "voice-irina" || res.Plan.Assets[0].Action != "install" {
			t.Fatalf("dry-run plan assets = %+v, want only voice-irina install", res.Plan.Assets)
		}
		opts := res.Plan.Assets[0].InstallOptions
		if opts["model_tag"] != "large" || opts["enable"] != false {
			t.Fatalf("dry-run install options = %+v, want model_tag=large enable=false", opts)
		}
		val, ok := cliPreviewSeedValue(res.Plan.Assets[0].Seeds, "custom_model")
		if !ok || val != "large" {
			t.Fatalf("dry-run asset seeds = %+v, want custom_model=large", res.Plan.Assets[0].Seeds)
		}
		if _, ok := cliPreviewSeedValue(res.Plan.Assets[0].Seeds, "custom_enabled"); ok {
			t.Fatalf("dry-run applied custom_enabled seed with enable=false: %+v", res.Plan.Assets[0].Seeds)
		}
		for _, w := range res.Warnings {
			if strings.Contains(w, "deferred") {
				t.Fatalf("dry-run unexpectedly deferred option validation: %q", w)
			}
		}
		assertCLIDryRunNoWrites(t, f.e)
	})

	t.Run("human_defaults", func(t *testing.T) {
		f, _ := newCLICompatOnlyFixture(t)
		code, out, errOut := f.e.run(append([]string{
			"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload",
			"--dry-run", "--recommended",
		}, f.idxArgs...)...)
		if code != 0 || errOut != "" {
			t.Fatalf("dry-run defaults = code %d out %q err %q", code, out, errOut)
		}
		for _, want := range []string{
			"Asset plan:", "voice-irina", "install options: enable=false, model_tag=small",
			"Seeds applied", "custom_model = small", "runtime config:",
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("human dry-run output missing %q:\n%s", want, out)
			}
		}
		assertCLIDryRunNoWrites(t, f.e)
	})
}

func TestPluginInstallDryRunPreviewRejectsInvalidOptions(t *testing.T) {
	cases := []struct {
		option string
		want   string
	}{
		{"bogus=1", `unknown install option "bogus"`},
		{"enable=yes", "install option enable must be true or false"},
		{"model_tag=medium", "install option model_tag is not one of the allowed enum values"},
	}
	for _, tc := range cases {
		t.Run(tc.option, func(t *testing.T) {
			f, _ := newCLICompatOnlyFixture(t)
			code, _, errOut := f.e.run(append([]string{
				"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload",
				"--dry-run", "--recommended", "--install-option", tc.option,
			}, f.idxArgs...)...)
			if code != configedit.ExitValidation || !strings.Contains(errOut, tc.want) {
				t.Fatalf("dry-run %s = code %d err %q, want validation error containing %q", tc.option, code, errOut, tc.want)
			}
			assertCLIDryRunNoWrites(t, f.e)
		})
	}
}

func TestPluginInstallDryRunPreviewRequiredOption(t *testing.T) {
	t.Run("missing_rejected", func(t *testing.T) {
		f := newCLIRequiredOptionFixture(t)
		code, _, errOut := f.e.run(append([]string{
			"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload",
			"--dry-run", "--recommended",
		}, f.idxArgs...)...)
		if code != configedit.ExitValidation || !strings.Contains(errOut, `install option "model_tag" is required`) {
			t.Fatalf("dry-run missing required option = code %d err %q", code, errOut)
		}
		assertCLIDryRunNoWrites(t, f.e)
	})

	t.Run("supplied_resolves_seed", func(t *testing.T) {
		f := newCLIRequiredOptionFixture(t)
		code, out, errOut := f.e.run(append([]string{
			"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload",
			"--dry-run", "--recommended", "--install-option", "model_tag=large", "--json",
		}, f.idxArgs...)...)
		if code != 0 || errOut != "" {
			t.Fatalf("dry-run required supplied = code %d out %q err %q", code, out, errOut)
		}
		var res pluginmgr.OperationResult
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			t.Fatalf("dry-run JSON: %v\n%s", err, out)
		}
		if !res.DryRun || res.Plan == nil || len(res.Plan.Assets) != 1 {
			t.Fatalf("dry-run result missing plan asset: %+v", res)
		}
		if got := res.Plan.Assets[0].InstallOptions["model_tag"]; got != "large" {
			t.Fatalf("plan model_tag = %v, want large", got)
		}
		val, ok := cliPreviewSeedValue(res.Plan.Assets[0].Seeds, "custom_model")
		if !ok || val != "large" {
			t.Fatalf("plan seeds = %+v, want custom_model=large", res.Plan.Assets[0].Seeds)
		}
		assertCLIDryRunNoWrites(t, f.e)
	})
}

func TestPluginAssetInstallDryRunNoWrites(t *testing.T) {
	f := newCLIWaveFixture(t, "voice = \"en\"\n")
	cliInstallPluginNoAssets(t, f.e, f.index)
	configPath := f.e.paths.EngineConfigPath("custom")
	before, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read config before: %v", err)
	}
	code, out, errOut := f.e.run(append([]string{
		"asset", "install", "custom", "--recommended", "--dry-run", "--no-reload", "--json",
	}, f.idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("asset dry-run = code %d out %q err %q", code, out, errOut)
	}
	var res pluginmgr.AssetResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("asset dry-run JSON: %v\n%s", err, out)
	}
	if !res.DryRun || res.Changed || res.Engine != "custom" || res.SchemaVersion != 1 {
		t.Fatalf("asset dry-run result = %+v", res)
	}
	if len(res.Assets) != 1 || res.Assets[0].ID != "voice-small" || res.Assets[0].Action != "install" {
		t.Fatalf("asset dry-run actions = %+v", res.Assets)
	}
	foundSeed := false
	for _, s := range res.Seeds {
		if s.RuntimeKey == "custom_model" && s.Value == "small" {
			foundSeed = true
		}
	}
	if !foundSeed {
		t.Fatalf("asset dry-run seeds missing custom_model=small: %+v", res.Seeds)
	}
	after, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read config after: %v", err)
	}
	if string(before) != string(after) {
		t.Fatalf("asset dry-run modified config: before %q after %q", before, after)
	}
	assertLedgerIDs(t, f.ledgerIDs(t))
	mustNotExist(t, f.e.paths.EngineDataDir("custom"))

	// Human dry-run plan carries the seed and runtime-config note without
	// touching the tree.
	code, out, errOut = f.e.run(append([]string{
		"asset", "install", "custom", "--recommended", "--dry-run", "--no-reload",
	}, f.idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("asset human dry-run = code %d out %q err %q", code, out, errOut)
	}
	for _, want := range []string{
		"Asset plan:", "Host:", "voice-small",
		"Seeds applied (one-time, absent keys only):", "custom_model = small",
		"runtime config: unchanged (dry run",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("human dry-run output missing %q:\n%s", want, out)
		}
	}
	assertLedgerIDs(t, f.ledgerIDs(t))
	mustNotExist(t, f.e.paths.EngineDataDir("custom"))
}

func TestPluginInstallAllAssetsRollbackOnIncompatible(t *testing.T) {
	f := newCLIWaveFixture(t, "")
	code, _, errOut := f.e.run(append([]string{
		"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload",
		"--all-assets", "--yes",
	}, f.idxArgs...)...)
	if code != configedit.ExitValidation || !strings.Contains(errOut, "kernel") {
		t.Fatalf("install --all-assets with incompatible asset = code %d err %q", code, errOut)
	}
	mustNotExist(t, f.e.symlink("custom"))
	mustNotExist(t, f.e.ledgerPath("custom"))
	mustNotExist(t, pluginmgr.AssetLedgerPath(f.e.paths, "custom"))
	mustNotExist(t, f.e.paths.EngineDataDir("custom"))

	// The compatible subset still installs when selected explicitly.
	code, out, errOut := f.e.run(append([]string{
		"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload",
		"--asset", "voice-small", "--yes",
	}, f.idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("install explicit compatible asset = code %d out %q err %q", code, out, errOut)
	}
	assertLedgerIDs(t, f.ledgerIDs(t), "voice-small")
}

func TestPluginAssetInstallSelectorIntersectionsAndOptions(t *testing.T) {
	t.Run("all_with_language_filters", func(t *testing.T) {
		f, _ := newCLICompatOnlyFixture(t)
		cliInstallPluginNoAssets(t, f.e, f.index)
		code, out, errOut := f.e.run(append([]string{
			"asset", "install", "custom", "--all", "--language", "en",
			"--yes", "--no-reload", "--json",
		}, f.idxArgs...)...)
		if code != 0 || errOut != "" {
			t.Fatalf("--all --language en = code %d out %q err %q", code, out, errOut)
		}
		assertLedgerIDs(t, f.ledgerIDs(t), "voice-john")
	})

	t.Run("kind_language_voice_intersection", func(t *testing.T) {
		f, _ := newCLICompatOnlyFixture(t)
		cliInstallPluginNoAssets(t, f.e, f.index)
		code, out, errOut := f.e.run(append([]string{
			"asset", "install", "custom", "--kind", "voices", "--language", "ru",
			"--voice", "irina2", "--yes", "--no-reload", "--json",
		}, f.idxArgs...)...)
		if code != 0 || errOut != "" {
			t.Fatalf("kind+language+voice = code %d out %q err %q", code, out, errOut)
		}
		assertLedgerIDs(t, f.ledgerIDs(t), "voice-irina2")

		// A non-matching selector combination selects nothing before download.
		code, _, errOut = f.e.run(append([]string{
			"asset", "install", "custom", "--language", "en", "--voice", "irina2",
			"--yes", "--no-reload",
		}, f.idxArgs...)...)
		if code != configedit.ExitValidation || !strings.Contains(errOut, "no assets selected") {
			t.Fatalf("empty intersection = code %d err %q", code, errOut)
		}
		assertLedgerIDs(t, f.ledgerIDs(t), "voice-irina2")
	})

	t.Run("language_unknown_selects_none", func(t *testing.T) {
		f, _ := newCLICompatOnlyFixture(t)
		cliInstallPluginNoAssets(t, f.e, f.index)
		code, _, errOut := f.e.run(append([]string{
			"asset", "install", "custom", "--language", "zz", "--yes", "--no-reload",
		}, f.idxArgs...)...)
		if code != configedit.ExitValidation || !strings.Contains(errOut, "no assets selected") {
			t.Fatalf("unknown language = code %d err %q", code, errOut)
		}
		assertLedgerIDs(t, f.ledgerIDs(t))
	})

	t.Run("language_with_install_option_seeds_override", func(t *testing.T) {
		f, _ := newCLICompatOnlyFixture(t)
		cliInstallPluginNoAssets(t, f.e, f.index)
		code, out, errOut := f.e.run(append([]string{
			"asset", "install", "custom", "--language", "en",
			"--install-option", "model_tag=large", "--yes", "--no-reload", "--json",
		}, f.idxArgs...)...)
		if code != 0 || errOut != "" {
			t.Fatalf("language + install option = code %d out %q err %q", code, out, errOut)
		}
		assertLedgerIDs(t, f.ledgerIDs(t), "voice-john")
		cfg, err := os.ReadFile(f.e.paths.EngineConfigPath("custom"))
		if err != nil || !strings.Contains(string(cfg), `custom_model = "large"`) {
			t.Fatalf("seeded config = %q err %v", cfg, err)
		}
	})

	t.Run("explicit_duplicate_ids", func(t *testing.T) {
		f, _ := newCLICompatOnlyFixture(t)
		cliInstallPluginNoAssets(t, f.e, f.index)
		code, _, errOut := f.e.run(append([]string{
			"asset", "install", "custom", "voice-irina", "voice-irina",
			"--yes", "--no-reload",
		}, f.idxArgs...)...)
		if code != configedit.ExitUsage || !strings.Contains(errOut, "specified more than once") {
			t.Fatalf("duplicate explicit id = code %d err %q", code, errOut)
		}
		assertLedgerIDs(t, f.ledgerIDs(t))
		mustNotExist(t, f.e.paths.EngineDataDir("custom"))
	})

	t.Run("install_option_parse_and_unknown_errors", func(t *testing.T) {
		f, _ := newCLICompatOnlyFixture(t)
		cliInstallPluginNoAssets(t, f.e, f.index)
		cases := []struct {
			args []string
			code int
			want string
		}{
			{[]string{"asset", "install", "custom", "voice-irina", "--install-option", "noequals", "--yes"}, configedit.ExitUsage, "expected key=value"},
			{[]string{"asset", "install", "custom", "voice-irina", "--install-option", "model_tag=small", "--install-option", "model_tag=large", "--yes"}, configedit.ExitUsage, "duplicate --install-option"},
			{[]string{"asset", "install", "custom", "voice-irina", "--install-option", "unknown=1", "--yes"}, configedit.ExitValidation, "unknown install option"},
			{[]string{"asset", "install", "custom", "voice-irina", "--install-option", "model_tag=huge", "--yes"}, configedit.ExitValidation, "model_tag"},
			{[]string{"asset", "install", "custom", "voice-irina", "--install-option", "enable=yes", "--yes"}, configedit.ExitValidation, "enable"},
		}
		for _, tc := range cases {
			code, _, errOut := f.e.run(append(append(tc.args, f.idxArgs...), "--no-reload")...)
			if code != tc.code || !strings.Contains(errOut, tc.want) {
				t.Fatalf("args %v = code %d err %q, want code %d containing %q", tc.args, code, errOut, tc.code, tc.want)
			}
			assertLedgerIDs(t, f.ledgerIDs(t))
			mustNotExist(t, f.e.paths.EngineDataDir("custom"))
		}
	})

	t.Run("all_of_kind_without_kind_and_install_option_only", func(t *testing.T) {
		f, _ := newCLICompatOnlyFixture(t)
		cliInstallPluginNoAssets(t, f.e, f.index)
		code, _, errOut := f.e.run(append([]string{
			"asset", "install", "custom", "--all-of-kind", "--yes", "--no-reload",
		}, f.idxArgs...)...)
		if code != configedit.ExitUsage || !strings.Contains(errOut, "--all-of-kind requires --kind") {
			t.Fatalf("--all-of-kind alone = code %d err %q", code, errOut)
		}
		assertLedgerIDs(t, f.ledgerIDs(t))
	})
}

func TestPluginInstallRecommendedOptionsAndEOFDefaults(t *testing.T) {
	t.Run("recommended_with_install_option_override", func(t *testing.T) {
		f, _ := newCLICompatOnlyFixture(t)
		code, out, errOut := f.e.run(append([]string{
			"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload",
			"--recommended", "--install-option", "model_tag=large", "--json",
		}, f.idxArgs...)...)
		if code != 0 || errOut != "" {
			t.Fatalf("install --recommended option = code %d out %q err %q", code, out, errOut)
		}
		assertLedgerIDs(t, f.ledgerIDs(t), "voice-irina")
		cfg, err := os.ReadFile(f.e.paths.EngineConfigPath("custom"))
		if err != nil || !strings.Contains(string(cfg), `custom_model = "large"`) {
			t.Fatalf("seeded config = %q err %v", cfg, err)
		}
	})

	t.Run("install_prompt_eof_is_yes", func(t *testing.T) {
		f, _ := newCLICompatOnlyFixture(t)
		opts := f.e.baseOptions()
		opts.StdinTTY, opts.StdoutTTY = true, true
		opts.In = strings.NewReader("")
		code, out, errOut := f.e.runOpts(opts, append([]string{
			"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload",
		}, f.idxArgs...)...)
		if code != 0 || errOut != "" {
			t.Fatalf("install EOF = code %d out %q err %q", code, out, errOut)
		}
		if strings.Count(out, "Install recommended assets? [Y/n]") != 1 {
			t.Fatalf("prompt missing/duplicated:\n%s", out)
		}
		assertLedgerIDs(t, f.ledgerIDs(t), "voice-irina")
	})

	t.Run("asset_selector_eof_is_no", func(t *testing.T) {
		f, _ := newCLICompatOnlyFixture(t)
		cliInstallPluginNoAssets(t, f.e, f.index)
		opts := f.e.baseOptions()
		opts.StdinTTY, opts.StdoutTTY = true, true
		opts.In = strings.NewReader("")
		code, out, errOut := f.e.runOpts(opts, append([]string{
			"asset", "install", "custom", "--recommended", "--no-reload",
		}, f.idxArgs...)...)
		if code != configedit.ExitOperational || errOut != "" {
			t.Fatalf("selector EOF = code %d out %q err %q", code, out, errOut)
		}
		if !strings.Contains(out, "Install the selected assets? [y/N]") || !strings.Contains(out, "aborted") {
			t.Fatalf("selector EOF output = %q", out)
		}
		assertLedgerIDs(t, f.ledgerIDs(t))
		mustNotExist(t, f.e.paths.EngineDataDir("custom"))
	})

	t.Run("unsigned_prompt_eof_is_no", func(t *testing.T) {
		e := newPluginTestEnv(t)
		unsigned, _ := e.bundle(pluginBundleSpec{Engine: "epsilon", Version: "1.0.0", Sign: false})
		opts := e.baseOptions()
		opts.StdinTTY, opts.StdoutTTY = true, true
		opts.In = strings.NewReader("")
		code, out, errOut := e.runOpts(opts, "install", "--file", unsigned, "--trust-key", e.trustKeyPath,
			"--allow-unsigned", "--no-check", "--no-reload")
		if code != configedit.ExitOperational || errOut != "" {
			t.Fatalf("unsigned EOF = code %d out %q err %q", code, out, errOut)
		}
		if !strings.Contains(out, "Install with unsigned verification allowed? [y/N]") || !strings.Contains(out, "aborted") {
			t.Fatalf("unsigned EOF output = %q", out)
		}
		mustNotExist(t, e.symlink("epsilon"))
		mustNotExist(t, e.ledgerPath("epsilon"))
	})
}

func TestPluginInstallSelectorConflictsAndInvalidOptions(t *testing.T) {
	f, _ := newCLICompatOnlyFixture(t)
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload", "--no-assets", "--language", "ru"}, "--no-assets cannot be combined"},
		{[]string{"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload", "--no-assets", "--install-option", "model_tag=large"}, "--no-assets cannot be combined"},
		{[]string{"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload", "--asset", "voice-irina", "--asset-kind", "voices"}, "--asset cannot be combined"},
		{[]string{"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload", "--all-assets", "--asset-kind", "voices"}, "--all-assets cannot be combined"},
		{[]string{"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload", "--asset", "voice-irina", "--install-option", "bad"}, "expected key=value"},
		{[]string{"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload", "--asset", "voice-irina", "--install-option", "model_tag=small", "--install-option", "model_tag=large"}, "duplicate --install-option"},
	}
	for _, tc := range cases {
		code, _, errOut := f.e.run(append(tc.args, f.idxArgs...)...)
		if code != configedit.ExitUsage || !strings.Contains(errOut, tc.want) {
			t.Fatalf("args %v = code %d err %q, want usage containing %q", tc.args, code, errOut, tc.want)
		}
		mustNotExist(t, f.e.symlink("custom"))
		mustNotExist(t, f.e.ledgerPath("custom"))
	}
}

func TestPluginAssetListInvalidKindAndFilterCombination(t *testing.T) {
	f, _ := newCLICompatOnlyFixture(t)
	cliInstallPluginNoAssets(t, f.e, f.index)

	// Per-engine listing validates kind against the manifest.
	code, _, errOut := f.e.run(append([]string{
		"asset", "list", "custom", "--kind", "bogus",
	}, f.idxArgs...)...)
	if code != configedit.ExitValidation || !strings.Contains(errOut, "no asset kind") {
		t.Fatalf("invalid kind per-engine = code %d err %q", code, errOut)
	}

	// Combined filters intersect; unknown language yields an empty result.
	code, out, errOut := f.e.run(append([]string{
		"asset", "list", "custom", "--kind", "voices", "--language", "ru",
		"--compatible", "--recommended", "--json",
	}, f.idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("combined filters = code %d out %q err %q", code, out, errOut)
	}
	var res pluginmgr.AssetListResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("combined filter JSON: %v\n%s", err, out)
	}
	if len(res.Assets) != 1 || res.Assets[0].ID != "voice-irina" {
		t.Fatalf("combined filter assets = %+v", res.Assets)
	}

	code, out, errOut = f.e.run(append([]string{
		"asset", "list", "custom", "--language", "zz", "--json",
	}, f.idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("unknown language list = code %d out %q err %q", code, out, errOut)
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("unknown language JSON: %v\n%s", err, out)
	}
	if len(res.Assets) != 0 {
		t.Fatalf("unknown language assets = %+v, want empty", res.Assets)
	}
}
