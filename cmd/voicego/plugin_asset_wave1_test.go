package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"voicego/internal/configedit"
	"voicego/internal/hostcompat"
	"voicego/internal/pluginmgr"
	vgruntime "voicego/internal/runtime"
)

type cliWaveFixture struct {
	e       *pluginTestEnv
	index   string
	idxArgs []string
	bundle  string
	small   pluginmgr.CatalogAssetDescriptor
	big     pluginmgr.CatalogAssetDescriptor
	extra   pluginmgr.CatalogAssetDescriptor
	old     pluginmgr.CatalogAssetDescriptor
}

// newCLIWaveFixture builds a catalog with recommended compatible Russian
// voice-small, additional Russian voice-big, non-recommended English
// voice-extra, and recommended host-incompatible voice-old.
func newCLIWaveFixture(t *testing.T, preConfig string) *cliWaveFixture {
	t.Helper()
	e := newPluginTestEnv(t)
	if preConfig != "" {
		text := strings.ReplaceAll(preConfig, "{DATA_DIR}", e.paths.EngineDataDir("custom"))
		writeTestFixture(t, e.paths.EngineConfigPath("custom"), []byte(text), 0o600)
	}
	dir := filepath.Join(e.parent, "assets")
	archiveSmall := cliWriteAssetArchive(t, dir, "voice-small", "1.0.0", "model-small")
	archiveBig := cliWriteAssetArchive(t, dir, "voice-big", "1.0.0", "model-big")
	archiveExtra := cliWriteAssetArchive(t, dir, "voice-extra", "1.0.0", "model-extra")
	archiveOld := cliWriteAssetArchive(t, dir, "voice-old", "1.0.0", "model-old")
	base := cliServeAssets(t, dir)

	small := cliAssetDescriptor(t, "voice-small", "1.0.0", archiveSmall, base+"/"+filepath.Base(archiveSmall), func(d *pluginmgr.CatalogAssetDescriptor) {
		d.Recommended = true
		d.DisplayName = "Russian Irina"
		d.Description = "Recommended Russian voice model"
		d.Language = "ru"
		d.Voice = "irina"
	})
	big := cliAssetDescriptor(t, "voice-big", "1.0.0", archiveBig, base+"/"+filepath.Base(archiveBig), func(d *pluginmgr.CatalogAssetDescriptor) {
		d.DisplayName = "Russian Big"
		d.Description = "Large Russian voice model"
		d.Language = "ru"
		d.Voice = "irina2"
		d.License = "Apache-2.0"
		d.LicenseClass = "free"
	})
	extra := cliAssetDescriptor(t, "voice-extra", "1.0.0", archiveExtra, base+"/"+filepath.Base(archiveExtra), func(d *pluginmgr.CatalogAssetDescriptor) {
		d.DisplayName = "English John"
		d.Description = "English voice model"
		d.Language = "en"
		d.Voice = "john"
	})
	old := cliAssetDescriptor(t, "voice-old", "1.0.0", archiveOld, base+"/"+filepath.Base(archiveOld), func(d *pluginmgr.CatalogAssetDescriptor) {
		d.Recommended = true
		d.DisplayName = "Unsupported Old Voice"
		d.Description = "Requires a newer kernel"
		d.Language = "ru"
		d.Voice = "old"
		baseArt := d.Artifacts[0]
		d.Artifacts = []pluginmgr.CatalogArtifact{{
			Variant: "native-legacy", OS: runtime.GOOS, Arch: runtime.GOARCH,
			URL: baseArt.URL, SHA256: baseArt.SHA256, Size: baseArt.Size, Format: "tar.gz",
			HostRequirements: hostcompat.HostRequirements{
				OS: runtime.GOOS, Arch: runtime.GOARCH,
				KernelMin: "99.0", BundledLibs: []string{},
			},
		}}
	})

	bundle := cliAssetBundle(t, e, "1.0.0")
	cat := cliAssetCatalog(t, e, map[string]string{"1.0.0": bundle},
		[]pluginmgr.CatalogAssetDescriptor{small, big, extra, old})
	cp := cat.Plugins["custom"]
	cp.Description = "Synthetic speech engine for tests"
	cp.Tags = []string{"tts", "offline"}
	cv := cp.Versions["1.0.0"]
	cv.License = "MIT"
	cv.LicenseURL = "https://example.test/plugin-license"
	cv.LicenseClass = "free"
	cv.SourceURL = "https://example.test/plugin-source"
	cv.SourceRevision = "custom-src-1"
	cv.BuildRecipe = "scripts/build_custom.py"
	cv.Voices = json.RawMessage(`{"mode":"enumerated","items":[{"name":"irina","language":"ru"}]}`)
	baseVersionAsset := cv.Assets[0]
	cv.Assets = append(cv.Assets, pluginmgr.CatalogAsset{
		Variant: "native-legacy", OS: runtime.GOOS, Arch: runtime.GOARCH,
		URL: baseVersionAsset.URL, SHA256: baseVersionAsset.SHA256, Size: baseVersionAsset.Size, Format: "tar.gz",
		HostRequirements: &hostcompat.HostRequirements{
			OS: runtime.GOOS, Arch: runtime.GOARCH, KernelMin: "99.0", BundledLibs: []string{},
		},
	})
	cp.Versions["1.0.0"] = cv
	cat.Plugins["custom"] = cp

	index := e.catalog(cat, true)
	return &cliWaveFixture{
		e: e, index: index, idxArgs: cliCatalogArgs(index, e), bundle: bundle,
		small: small, big: big, extra: extra, old: old,
	}
}

func (f *cliWaveFixture) ledgerIDs(t *testing.T) map[string]bool {
	t.Helper()
	path := pluginmgr.AssetLedgerPath(f.e.paths, "custom")
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return map[string]bool{}
	}
	ledger := cliReadAssetLedger(t, f.e, "custom")
	out := map[string]bool{}
	for id := range ledger.Assets {
		out[id] = true
	}
	return out
}

func assertLedgerIDs(t *testing.T, got map[string]bool, want ...string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("installed assets = %v, want %v", got, want)
	}
	for _, id := range want {
		if !got[id] {
			t.Fatalf("installed assets = %v, missing %s", got, id)
		}
	}
}

func TestPluginInstallRecommendedPromptModes(t *testing.T) {
	t.Run("tty_enter_accepts_recommended", func(t *testing.T) {
		f := newCLIWaveFixture(t, "")
		opts := f.e.baseOptions()
		opts.StdinTTY, opts.StdoutTTY = true, true
		opts.In = strings.NewReader("\n")
		code, out, errOut := f.e.runOpts(opts, append([]string{
			"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload",
		}, f.idxArgs...)...)
		if code != 0 || errOut != "" {
			t.Fatalf("tty enter install = code %d out %q err %q", code, out, errOut)
		}
		const prompt = "Install recommended assets? [Y/n]"
		if got := strings.Count(out, prompt); got != 1 {
			t.Fatalf("prompt count = %d output:\n%s", got, out)
		}
		idx := strings.Index(out, prompt)
		before, after := out[:idx], out[idx+len(prompt):]
		for _, want := range []string{
			"Asset plan for custom", "voice-small", "Recommended Russian voice model",
			"license: CC-BY-4.0", "host requirements: os=any arch=any",
			"install options: enable=false, model_tag=small",
			"Plugin config: would create", "runtime config: new template plus absent-key seeds",
			"Seeds applied", "custom_model = small",
		} {
			if !strings.Contains(before, want) {
				t.Fatalf("pre-prompt disclosure missing %q:\n%s", want, before)
			}
		}
		for _, want := range []string{"Assets:", "chosen: any/any data"} {
			if !strings.Contains(after, want) {
				t.Fatalf("post-prompt result missing %q:\n%s", want, after)
			}
		}
		if strings.Contains(before, "voice-extra") || strings.Contains(before, "voice-old") {
			t.Fatalf("recommended plan included non-recommended/incompatible assets:\n%s", before)
		}
		assertLedgerIDs(t, f.ledgerIDs(t), "voice-small")
		cfg, err := os.ReadFile(f.e.paths.EngineConfigPath("custom"))
		if err != nil || !strings.Contains(string(cfg), `custom_model = "small"`) {
			t.Fatalf("seeded config = %q err %v", cfg, err)
		}
		if _, err := os.Stat(f.e.symlink("custom")); err != nil {
			t.Fatalf("plugin symlink missing: %v", err)
		}
	})

	t.Run("tty_decline_installs_plugin_only", func(t *testing.T) {
		f := newCLIWaveFixture(t, "")
		opts := f.e.baseOptions()
		opts.StdinTTY, opts.StdoutTTY = true, true
		opts.In = strings.NewReader("n\n")
		code, out, errOut := f.e.runOpts(opts, append([]string{
			"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload",
		}, f.idxArgs...)...)
		if code != 0 || errOut != "" {
			t.Fatalf("tty decline install = code %d out %q err %q", code, out, errOut)
		}
		if strings.Count(out, "Install recommended assets? [Y/n]") != 1 {
			t.Fatalf("prompt missing/duplicated:\n%s", out)
		}
		wantLater := "Recommended assets were not installed. Run: voicego plugin asset install custom --recommended"
		if !strings.Contains(out, wantLater) {
			t.Fatalf("decline output missing later command %q:\n%s", wantLater, out)
		}
		if _, err := os.Stat(f.e.symlink("custom")); err != nil {
			t.Fatalf("plugin symlink missing after decline: %v", err)
		}
		cfg, err := os.ReadFile(f.e.paths.EngineConfigPath("custom"))
		if err != nil || !strings.Contains(string(cfg), `voice = "en"`) || strings.Contains(string(cfg), "custom_model") {
			t.Fatalf("declined config = %q err %v", cfg, err)
		}
		if _, err := os.Stat(filepath.Join(f.e.paths.EngineDataDir("custom"), "voice-small")); !os.IsNotExist(err) {
			t.Fatalf("decline install created asset tree: %v", err)
		}
		assertLedgerIDs(t, f.ledgerIDs(t))

		// The printed follow-up command installs the recommended set later.
		code, out, errOut = f.e.run(append([]string{
			"asset", "install", "custom", "--recommended", "--yes", "--no-reload", "--json",
		}, f.idxArgs...)...)
		if code != 0 || errOut != "" {
			t.Fatalf("later asset install = code %d out %q err %q", code, out, errOut)
		}
		assertLedgerIDs(t, f.ledgerIDs(t), "voice-small")
	})

	t.Run("non_tty_auto_installs_recommended", func(t *testing.T) {
		f := newCLIWaveFixture(t, "")
		code, out, errOut := f.e.run(append([]string{
			"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload",
		}, f.idxArgs...)...)
		if code != 0 || errOut != "" {
			t.Fatalf("non-tty install = code %d out %q err %q", code, out, errOut)
		}
		if strings.Contains(out, "Install recommended assets?") {
			t.Fatalf("non-tty install prompted:\n%s", out)
		}
		assertLedgerIDs(t, f.ledgerIDs(t), "voice-small")
		cfg, err := os.ReadFile(f.e.paths.EngineConfigPath("custom"))
		if err != nil || !strings.Contains(string(cfg), `custom_model = "small"`) {
			t.Fatalf("seeded config = %q err %v", cfg, err)
		}
	})

	t.Run("json_never_prompts", func(t *testing.T) {
		f := newCLIWaveFixture(t, "")
		opts := f.e.baseOptions()
		opts.StdinTTY, opts.StdoutTTY = true, true
		opts.In = strings.NewReader("n\n")
		opts.Global.JSON = true
		code, out, errOut := f.e.runOpts(opts, append([]string{
			"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload", "--json",
		}, f.idxArgs...)...)
		if code != 0 || errOut != "" {
			t.Fatalf("json install = code %d out %q err %q", code, out, errOut)
		}
		if strings.Contains(out, "Install recommended assets?") || strings.Contains(errOut, "Install recommended assets?") {
			t.Fatalf("json install prompted: out %q err %q", out, errOut)
		}
		var res pluginmgr.OperationResult
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			t.Fatalf("json install output: %v\n%s", err, out)
		}
		assertLedgerIDs(t, f.ledgerIDs(t), "voice-small")
	})

	t.Run("no_assets_skips_prompt", func(t *testing.T) {
		f := newCLIWaveFixture(t, "")
		opts := f.e.baseOptions()
		opts.StdinTTY, opts.StdoutTTY = true, true
		opts.In = strings.NewReader("y\n")
		code, out, errOut := f.e.runOpts(opts, append([]string{
			"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload", "--no-assets",
		}, f.idxArgs...)...)
		if code != 0 || errOut != "" {
			t.Fatalf("--no-assets install = code %d out %q err %q", code, out, errOut)
		}
		if strings.Contains(out, "Install recommended assets?") {
			t.Fatalf("--no-assets install prompted:\n%s", out)
		}
		assertLedgerIDs(t, f.ledgerIDs(t))
		if _, err := os.Stat(filepath.Join(f.e.paths.EngineDataDir("custom"), "voice-small")); !os.IsNotExist(err) {
			t.Fatalf("--no-assets install created asset tree: %v", err)
		}
		cfg, err := os.ReadFile(f.e.paths.EngineConfigPath("custom"))
		if err != nil || strings.Contains(string(cfg), "custom_model") {
			t.Fatalf("--no-assets config = %q err %v", cfg, err)
		}
	})

	t.Run("explicit_language_override", func(t *testing.T) {
		f := newCLIWaveFixture(t, "")
		opts := f.e.baseOptions()
		opts.StdinTTY, opts.StdoutTTY = true, true
		opts.In = strings.NewReader("n\n")
		code, out, errOut := f.e.runOpts(opts, append([]string{
			"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload", "--language", "en",
		}, f.idxArgs...)...)
		if code != 0 || errOut != "" {
			t.Fatalf("--language install = code %d out %q err %q", code, out, errOut)
		}
		if strings.Contains(out, "Install recommended assets?") {
			t.Fatalf("explicit selector prompted:\n%s", out)
		}
		assertLedgerIDs(t, f.ledgerIDs(t), "voice-extra")
	})

	t.Run("explicit_voice_override", func(t *testing.T) {
		f := newCLIWaveFixture(t, "")
		opts := f.e.baseOptions()
		opts.StdinTTY, opts.StdoutTTY = true, true
		opts.In = strings.NewReader("n\n")
		code, out, errOut := f.e.runOpts(opts, append([]string{
			"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload", "--voice", "john",
		}, f.idxArgs...)...)
		if code != 0 || errOut != "" {
			t.Fatalf("--voice install = code %d out %q err %q", code, out, errOut)
		}
		if strings.Contains(out, "Install recommended assets?") {
			t.Fatalf("explicit selector prompted:\n%s", out)
		}
		assertLedgerIDs(t, f.ledgerIDs(t), "voice-extra")
	})

	t.Run("explicit_flags_conflict", func(t *testing.T) {
		f := newCLIWaveFixture(t, "")
		cases := [][]string{
			{"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload", "--no-assets", "--recommended"},
			{"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload", "--all-assets", "--recommended"},
			{"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload", "--asset", "voice-small", "--language", "ru"},
		}
		for _, args := range cases {
			code, _, errOut := f.e.run(append(args, f.idxArgs...)...)
			if code != configedit.ExitUsage {
				t.Fatalf("args %v = code %d err %q, want usage", args, code, errOut)
			}
		}
	})

	t.Run("file_install_without_catalog_warns_plugin_only", func(t *testing.T) {
		e := newPluginTestEnv(t)
		bundle := cliAssetBundle(t, e, "1.0.0")
		code, out, errOut := e.run("install", "--file", bundle, "--trust-key", e.trustKeyPath, "--no-check", "--no-reload")
		if code != 0 || errOut != "" {
			t.Fatalf("--file install = code %d out %q err %q", code, out, errOut)
		}
		if !strings.Contains(out, "warning:") || !strings.Contains(out, "without catalog assets") {
			t.Fatalf("--file install missing catalog warning:\n%s", out)
		}
		if _, err := os.Stat(pluginmgr.AssetLedgerPath(e.paths, "custom")); !os.IsNotExist(err) {
			t.Fatalf("--file install without catalog created asset ledger: %v", err)
		}
	})

	t.Run("incompatible_explicit_asset_fails_before_download", func(t *testing.T) {
		f := newCLIWaveFixture(t, "")
		cliInstallPluginNoAssets(t, f.e, f.index)
		code, _, errOut := f.e.run(append([]string{
			"asset", "install", "custom", "voice-old", "--yes", "--no-reload",
		}, f.idxArgs...)...)
		if code != configedit.ExitValidation || !strings.Contains(errOut, "kernel") {
			t.Fatalf("incompatible explicit install = code %d err %q", code, errOut)
		}
		assertLedgerIDs(t, f.ledgerIDs(t))
		if _, err := os.Stat(filepath.Join(f.e.paths.EngineDataDir("custom"), "voice-old")); !os.IsNotExist(err) {
			t.Fatalf("incompatible asset downloaded/created tree: %v", err)
		}
	})
}

func TestPluginInstallSeedsSkippedAndSingleReload(t *testing.T) {
	f := newCLIWaveFixture(t, "voice = \"en\"\ndata_path = \"{DATA_DIR}\"\ncustom_model = \"existing\"\n")
	rt := f.e.writeRuntimeFixture(t, 1)
	sig := &pluginFakeSignaler{}
	sig.hook = f.e.reloadHook(t, rt, vgruntime.OutcomeAccepted)
	opts := f.e.baseOptions()
	opts.Signaler = sig
	code, out, errOut := f.e.runOpts(opts, append([]string{
		"install", "custom", "--version", "1.0.0", "--no-check", "--wait", "2s",
	}, f.idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("install with reload = code %d out %q err %q", code, out, errOut)
	}
	if !strings.Contains(out, "Seeds skipped:") || !strings.Contains(out, "custom_model = small (key_present)") {
		t.Fatalf("install output missing skipped seed report:\n%s", out)
	}
	if strings.Contains(out, "Seeds applied") {
		t.Fatalf("install reported applied seeds:\n%s", out)
	}
	cfg, err := os.ReadFile(f.e.paths.EngineConfigPath("custom"))
	wantCfg := "voice = \"en\"\ndata_path = \"" + f.e.paths.EngineDataDir("custom") + "\"\ncustom_model = \"existing\""
	if err != nil || strings.TrimSpace(string(cfg)) != wantCfg {
		t.Fatalf("existing config changed: %q err %v", cfg, err)
	}
	if sig.count() != 1 {
		t.Fatalf("reload signals = %d, want 1", sig.count())
	}
	if rt.Generation != 2 {
		t.Fatalf("runtime generation = %d, want 2", rt.Generation)
	}
	assertLedgerIDs(t, f.ledgerIDs(t), "voice-small")
}

func TestPluginHostVersionFallback(t *testing.T) {
	if got := pluginHostVersion(""); got != "2.8.2" {
		t.Fatalf("pluginHostVersion empty = %q", got)
	}
	if got := pluginHostVersion("dev"); got != "2.8.2" {
		t.Fatalf("pluginHostVersion dev = %q", got)
	}
	if got := pluginHostVersion("2.7.0"); got != "2.7.0" {
		t.Fatalf("pluginHostVersion 2.7.0 = %q", got)
	}
}

func TestPluginAssetInstallSelectorsAndOptionalEngine(t *testing.T) {
	t.Run("optional_engine_unambiguous_id", func(t *testing.T) {
		f := newCLIWaveFixture(t, "")
		cliInstallPluginNoAssets(t, f.e, f.index)
		code, out, errOut := f.e.run(append([]string{
			"asset", "install", "voice-small", "--yes", "--no-reload", "--json",
		}, f.idxArgs...)...)
		if code != 0 || errOut != "" {
			t.Fatalf("asset install without engine = code %d out %q err %q", code, out, errOut)
		}
		var res pluginmgr.AssetResult
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			t.Fatalf("asset result json: %v\n%s", err, out)
		}
		if res.SchemaVersion != 1 || res.Engine != "custom" {
			t.Fatalf("asset result = schema %d engine %q", res.SchemaVersion, res.Engine)
		}
		assertLedgerIDs(t, f.ledgerIDs(t), "voice-small")
	})

	t.Run("optional_engine_unknown_id", func(t *testing.T) {
		f := newCLIWaveFixture(t, "")
		cliInstallPluginNoAssets(t, f.e, f.index)
		code, _, errOut := f.e.run(append([]string{
			"asset", "install", "missing-id", "--yes", "--no-reload",
		}, f.idxArgs...)...)
		if code != configedit.ExitValidation || !strings.Contains(errOut, "not in the catalog for any installed engine") {
			t.Fatalf("unknown id = code %d err %q", code, errOut)
		}
	})

	t.Run("selectors_require_engine_or_ids", func(t *testing.T) {
		f := newCLIWaveFixture(t, "")
		cliInstallPluginNoAssets(t, f.e, f.index)
		code, _, errOut := f.e.run(append([]string{
			"asset", "install", "--recommended", "--yes", "--no-reload",
		}, f.idxArgs...)...)
		if code != configedit.ExitUsage {
			t.Fatalf("selector without engine = code %d err %q", code, errOut)
		}
	})

	t.Run("selector_tty_default_no_declines", func(t *testing.T) {
		f := newCLIWaveFixture(t, "")
		cliInstallPluginNoAssets(t, f.e, f.index)
		opts := f.e.baseOptions()
		opts.StdinTTY, opts.StdoutTTY = true, true
		opts.In = strings.NewReader("n\n")
		code, out, errOut := f.e.runOpts(opts, append([]string{
			"asset", "install", "custom", "--recommended", "--no-reload",
		}, f.idxArgs...)...)
		if code != configedit.ExitOperational || errOut != "" {
			t.Fatalf("tty decline = code %d out %q err %q", code, out, errOut)
		}
		for _, want := range []string{"Asset install plan for custom", "voice-small", "Install the selected assets? [y/N]", "aborted"} {
			if !strings.Contains(out, want) {
				t.Fatalf("tty decline output missing %q:\n%s", want, out)
			}
		}
		assertLedgerIDs(t, f.ledgerIDs(t))
	})

	t.Run("selector_tty_accepts", func(t *testing.T) {
		f := newCLIWaveFixture(t, "")
		cliInstallPluginNoAssets(t, f.e, f.index)
		opts := f.e.baseOptions()
		opts.StdinTTY, opts.StdoutTTY = true, true
		opts.In = strings.NewReader("y\n")
		code, out, errOut := f.e.runOpts(opts, append([]string{
			"asset", "install", "custom", "--recommended", "--no-reload",
		}, f.idxArgs...)...)
		if code != 0 || errOut != "" {
			t.Fatalf("tty accept = code %d out %q err %q", code, out, errOut)
		}
		if strings.Count(out, "Install the selected assets? [y/N]") != 1 {
			t.Fatalf("prompt missing/duplicated:\n%s", out)
		}
		assertLedgerIDs(t, f.ledgerIDs(t), "voice-small")
	})

	t.Run("selector_noninteractive_requires_yes", func(t *testing.T) {
		f := newCLIWaveFixture(t, "")
		cliInstallPluginNoAssets(t, f.e, f.index)
		code, _, errOut := f.e.run(append([]string{
			"asset", "install", "custom", "--recommended", "--no-reload",
		}, f.idxArgs...)...)
		want := "non-interactive asset install selection requires explicit ids or --yes"
		if code != configedit.ExitUsage || !strings.Contains(errOut, want) {
			t.Fatalf("noninteractive selector = code %d err %q", code, errOut)
		}
	})

	t.Run("selector_language_and_voice", func(t *testing.T) {
		f := newCLIWaveFixture(t, "")
		cliInstallPluginNoAssets(t, f.e, f.index)
		code, out, errOut := f.e.run(append([]string{
			"asset", "install", "custom", "--language", "en", "--yes", "--no-reload", "--json",
		}, f.idxArgs...)...)
		if code != 0 || errOut != "" {
			t.Fatalf("language install = code %d out %q err %q", code, out, errOut)
		}
		assertLedgerIDs(t, f.ledgerIDs(t), "voice-extra")
		code, out, errOut = f.e.run(append([]string{
			"asset", "install", "custom", "--voice", "irina2", "--yes", "--no-reload", "--json",
		}, f.idxArgs...)...)
		if code != 0 || errOut != "" {
			t.Fatalf("voice install = code %d out %q err %q", code, out, errOut)
		}
		assertLedgerIDs(t, f.ledgerIDs(t), "voice-extra", "voice-big")
	})

	t.Run("selector_recommended_filters_incompatible", func(t *testing.T) {
		f := newCLIWaveFixture(t, "")
		cliInstallPluginNoAssets(t, f.e, f.index)
		code, out, errOut := f.e.run(append([]string{
			"asset", "install", "custom", "--recommended", "--yes", "--no-reload", "--json",
		}, f.idxArgs...)...)
		if code != 0 || errOut != "" {
			t.Fatalf("recommended install = code %d out %q err %q", code, out, errOut)
		}
		if strings.Contains(out, "voice-old") {
			t.Fatalf("recommended selection included incompatible asset:\n%s", out)
		}
		assertLedgerIDs(t, f.ledgerIDs(t), "voice-small")
	})

	t.Run("selector_incompatible_fails_unmet_before_download", func(t *testing.T) {
		f := newCLIWaveFixture(t, "")
		cliInstallPluginNoAssets(t, f.e, f.index)
		code, _, errOut := f.e.run(append([]string{
			"asset", "install", "custom", "--language", "ru", "--yes", "--no-reload",
		}, f.idxArgs...)...)
		if code != configedit.ExitValidation || !strings.Contains(errOut, "kernel") {
			t.Fatalf("incompatible language selection = code %d err %q", code, errOut)
		}
		assertLedgerIDs(t, f.ledgerIDs(t))
		if _, err := os.Stat(filepath.Join(f.e.paths.EngineDataDir("custom"), "voice-old")); !os.IsNotExist(err) {
			t.Fatalf("incompatible selection created tree: %v", err)
		}
		code, _, errOut = f.e.run(append([]string{
			"asset", "install", "custom", "--kind", "voices", "--all-of-kind", "--yes", "--no-reload",
		}, f.idxArgs...)...)
		if code != configedit.ExitValidation || !strings.Contains(errOut, "kernel") {
			t.Fatalf("incompatible kind selection = code %d err %q", code, errOut)
		}
		assertLedgerIDs(t, f.ledgerIDs(t))
	})

	t.Run("selector_conflicts", func(t *testing.T) {
		f := newCLIWaveFixture(t, "")
		cliInstallPluginNoAssets(t, f.e, f.index)
		cases := [][]string{
			{"asset", "install", "custom", "--all", "--recommended"},
			{"asset", "install", "custom", "--all", "--kind", "voices"},
			{"asset", "install", "custom", "--all-of-kind", "--yes"},
			{"asset", "install", "custom", "voice-small", "--recommended"},
			{"asset", "install", "custom", "voice-small", "--language", "en"},
		}
		for _, args := range cases {
			code, _, errOut := f.e.run(append(args, f.idxArgs...)...)
			if code != configedit.ExitUsage {
				t.Fatalf("args %v = code %d err %q, want usage", args, code, errOut)
			}
		}
	})

	t.Run("optional_engine_ambiguous", func(t *testing.T) {
		e := newPluginTestEnv(t)
		dir := filepath.Join(e.parent, "assets")
		archive := cliWriteAssetArchive(t, dir, "voice-small", "1.0.0", "model-small")
		base := cliServeAssets(t, dir)
		desc := cliAssetDescriptor(t, "voice-small", "1.0.0", archive, base+"/"+filepath.Base(archive), nil)
		customBundle := cliAssetBundle(t, e, "1.0.0")
		altPath, _ := e.bundle(pluginBundleSpec{
			Engine: "alt", Version: "1.0.0", Sign: true,
			Template: "voice = \"en\"\n",
			Schema:   cliAssetSchema(),
			Runtime: &pluginmgr.ManifestRuntime{Requirements: []pluginmgr.Requirement{{
				ID: "voices", Kind: "data_dir", ConfigKey: "data_path",
				ProvidedBy: []string{"system", "user", "catalog"},
			}}},
			Assets: cliAssetManifest(),
		})
		cat := cliAssetCatalog(t, e, map[string]string{"1.0.0": customBundle}, []pluginmgr.CatalogAssetDescriptor{desc})
		altCat := buildPluginCatalog(t, "alt", e.pubB64, map[string]string{"1.0.0": altPath})
		cat.Plugins["alt"] = altCat.Plugins["alt"]
		altDesc := desc
		cat.Plugins["alt"] = func() pluginmgr.CatalogPlugin {
			p := cat.Plugins["alt"]
			p.Assets = []pluginmgr.CatalogAssetDescriptor{altDesc}
			return p
		}()
		cat.Plugins["custom"] = func() pluginmgr.CatalogPlugin {
			p := cat.Plugins["custom"]
			p.Assets = []pluginmgr.CatalogAssetDescriptor{desc}
			return p
		}()
		index := e.catalog(cat, true)
		idxArgs := cliCatalogArgs(index, e)
		for _, name := range []string{"custom", "alt"} {
			code, out, errOut := e.run(append([]string{
				"install", name, "--version", "1.0.0", "--no-check", "--no-reload", "--no-assets", "--json",
			}, idxArgs...)...)
			if code != 0 {
				t.Fatalf("install %s = code %d out %q err %q", name, code, out, errOut)
			}
		}
		code, _, errOut := e.run(append([]string{
			"asset", "install", "voice-small", "--yes", "--no-reload",
		}, idxArgs...)...)
		want := "asset ids match multiple engines (alt, custom); specify the engine"
		if code != configedit.ExitUsage || !strings.Contains(errOut, want) {
			t.Fatalf("ambiguous engine = code %d err %q", code, errOut)
		}
	})
}

func assetIDsByID(assets []pluginmgr.AssetView) map[string]pluginmgr.AssetView {
	out := map[string]pluginmgr.AssetView{}
	for _, a := range assets {
		out[a.ID] = a
	}
	return out
}

func TestPluginAssetListAggregateFiltersAndJSON(t *testing.T) {
	f := newCLIWaveFixture(t, "")
	code, out, errOut := f.e.run(append([]string{
		"install", "custom", "--version", "1.0.0", "--no-assets", "--no-check", "--no-reload", "--json",
	}, f.idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("install no assets = code %d out %q err %q", code, out, errOut)
	}
	code, out, errOut = f.e.run(append([]string{
		"asset", "install", "custom", "voice-small", "voice-extra", "--yes", "--no-reload", "--json",
	}, f.idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("install assets = code %d out %q err %q", code, out, errOut)
	}

	// Aggregate human listing shows every descriptor with compatibility,
	// license/provenance, host requirements and install state.
	code, out, errOut = f.e.run(append([]string{"asset", "list"}, f.idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("asset list = code %d out %q err %q", code, out, errOut)
	}
	for _, want := range []string{
		"Host:", "Assets:", "engine: custom",
		"voice-small — Russian Irina [voices, 1.0.0, installed, recommended,",
		"language: ru", "voice: irina", "license: CC-BY-4.0", "source: https://example.test/source @ deadbeef",
		"host requirements: os=any arch=any", "compatible: yes", "chosen: any/any data",
		"voice-extra — English John", "voice-old — Unsupported Old Voice [voices, 1.0.0, conflict, recommended,",
		"compatible: no (unmet: native-legacy: kernel", "voice-big — Russian Big [voices, 1.0.0, available,",
		"license: Apache-2.0", "[free]", " B]",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("asset list output missing %q:\n%s", want, out)
		}
	}

	// Aggregate JSON: schema 1, no engine key, host and assets present.
	code, out, errOut = f.e.run(append([]string{"asset", "list", "--json"}, f.idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("asset list json = code %d out %q err %q", code, out, errOut)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		t.Fatalf("asset list json decode: %v\n%s", err, out)
	}
	if _, ok := raw["engine"]; ok {
		t.Fatalf("aggregate asset list JSON must omit engine: %s", out)
	}
	for _, key := range []string{"schema_version", "host", "assets"} {
		if _, ok := raw[key]; !ok {
			t.Fatalf("asset list JSON missing %q: %s", key, out)
		}
	}
	var res pluginmgr.AssetListResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("asset list typed decode: %v", err)
	}
	if res.SchemaVersion != 1 || res.Engine != "" {
		t.Fatalf("asset list schema=%d engine=%q", res.SchemaVersion, res.Engine)
	}
	byID := assetIDsByID(res.Assets)
	if len(byID) != 4 {
		t.Fatalf("aggregate assets = %d, want 4: %s", len(byID), out)
	}
	if v := byID["voice-small"]; !v.Installed || !v.Compatible || !v.Recommended || v.HostRequirements == nil || v.Chosen == nil {
		t.Fatalf("voice-small view = %+v", v)
	}
	if v := byID["voice-old"]; v.Compatible || v.Installed || len(v.Unmet) == 0 || v.HostRequirements == nil {
		t.Fatalf("voice-old view = %+v", v)
	}

	// Per-engine JSON keeps engine and filters.
	code, out, errOut = f.e.run(append([]string{"asset", "list", "custom", "--json"}, f.idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("asset list custom json = code %d out %q err %q", code, out, errOut)
	}
	var engRes pluginmgr.AssetListResult
	if err := json.Unmarshal([]byte(out), &engRes); err != nil {
		t.Fatalf("per-engine decode: %v", err)
	}
	if engRes.Engine != "custom" || len(engRes.Assets) != 4 {
		t.Fatalf("per-engine listing engine=%q assets=%d", engRes.Engine, len(engRes.Assets))
	}

	listIDs := func(args ...string) []string {
		t.Helper()
		argv := append([]string{"asset", "list", "--json"}, args...)
		argv = append(argv, f.idxArgs...)
		code, out, errOut := f.e.run(argv...)
		if code != 0 || errOut != "" {
			t.Fatalf("asset list %v = code %d out %q err %q", args, code, out, errOut)
		}
		var r pluginmgr.AssetListResult
		if err := json.Unmarshal([]byte(out), &r); err != nil {
			t.Fatalf("asset list %v decode: %v", args, err)
		}
		ids := make([]string, 0, len(r.Assets))
		for _, a := range r.Assets {
			ids = append(ids, a.ID)
		}
		return ids
	}
	assertSet := func(label string, got, want []string) {
		t.Helper()
		gotSet := map[string]bool{}
		for _, id := range got {
			gotSet[id] = true
		}
		if len(got) != len(want) || len(gotSet) != len(want) {
			t.Fatalf("%s ids = %v, want %v", label, got, want)
		}
		for _, id := range want {
			if !gotSet[id] {
				t.Fatalf("%s ids = %v, missing %s", label, got, id)
			}
		}
	}
	assertSet("installed", listIDs("--installed"), []string{"voice-small", "voice-extra"})
	assertSet("compatible", listIDs("--compatible"), []string{"voice-small", "voice-big", "voice-extra"})
	assertSet("recommended", listIDs("--recommended"), []string{"voice-small", "voice-old"})
	assertSet("language ru", listIDs("--language", "ru"), []string{"voice-small", "voice-big", "voice-old"})
	assertSet("voice irina2", listIDs("--voice", "irina2"), []string{"voice-big"})
	assertSet("kind voices", listIDs("--kind", "voices"), []string{"voice-small", "voice-big", "voice-extra", "voice-old"})
	assertSet("kind case-insensitive", listIDs("--kind", "Voices"), []string{"voice-small", "voice-big", "voice-extra", "voice-old"})
	assertSet("query description", listIDs("--query", "newer kernel"), []string{"voice-old"})
}

func TestPluginSearchListAssetsAndAdditiveJSON(t *testing.T) {
	f := newCLIWaveFixture(t, "")
	code, out, errOut := f.e.run(append([]string{
		"install", "custom", "--version", "1.0.0", "--no-assets", "--no-check", "--no-reload", "--json",
	}, f.idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("install no assets = code %d out %q err %q", code, out, errOut)
	}
	code, out, errOut = f.e.run(append([]string{
		"asset", "install", "custom", "voice-small", "voice-extra", "--yes", "--no-reload", "--json",
	}, f.idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("install assets = code %d out %q err %q", code, out, errOut)
	}

	// Query matches asset display name, description, language and voice.
	for _, q := range []string{"English John", "English voice model", "john", "en"} {
		code, out, errOut = f.e.run(append([]string{"search", q, "--json"}, f.idxArgs...)...)
		if code != 0 || errOut != "" {
			t.Fatalf("search %q = code %d out %q err %q", q, code, out, errOut)
		}
		var sr pluginmgr.SearchResult
		if err := json.Unmarshal([]byte(out), &sr); err != nil {
			t.Fatalf("search %q decode: %v", q, err)
		}
		if len(sr.Plugins) != 1 || sr.Plugins[0].Engine != "custom" {
			t.Fatalf("search %q plugins = %+v", q, sr.Plugins)
		}
	}
	// Query matches declared manifest voices.
	code, out, errOut = f.e.run(append([]string{"search", "irina", "--json"}, f.idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("search declared voice = code %d out %q err %q", code, out, errOut)
	}
	var sr pluginmgr.SearchResult
	if err := json.Unmarshal([]byte(out), &sr); err != nil {
		t.Fatalf("search declared voice decode: %v", err)
	}
	if len(sr.Plugins) != 1 || sr.Plugins[0].Voices == nil || len(sr.Plugins[0].Voices.Items) != 1 {
		t.Fatalf("search declared voice = %+v", sr.Plugins)
	}

	// Filter selectors narrow plugin assets to the matching subset.
	code, out, errOut = f.e.run(append([]string{"search", "--language", "en", "--kind", "voices", "--voice", "john", "--json"}, f.idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("search filter = code %d out %q err %q", code, out, errOut)
	}
	if err := json.Unmarshal([]byte(out), &sr); err != nil {
		t.Fatalf("search filter decode: %v", err)
	}
	if len(sr.Plugins) != 1 || len(sr.Plugins[0].Assets) != 1 || sr.Plugins[0].Assets[0].ID != "voice-extra" || sr.Plugins[0].AssetCount != 1 {
		t.Fatalf("search filter result = %+v", sr.Plugins)
	}
	// --compatible removes voice-old.
	code, out, errOut = f.e.run(append([]string{"search", "--compatible", "--json"}, f.idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("search compatible = code %d out %q err %q", code, out, errOut)
	}
	if err := json.Unmarshal([]byte(out), &sr); err != nil {
		t.Fatalf("search compatible decode: %v", err)
	}
	if len(sr.Plugins) != 1 || len(sr.Plugins[0].Assets) != 3 || sr.Plugins[0].AssetCount != 3 {
		t.Fatalf("search compatible assets = %+v", sr.Plugins)
	}
	for _, a := range sr.Plugins[0].Assets {
		if a.ID == "voice-old" || !a.Compatible {
			t.Fatalf("search compatible included incompatible asset: %+v", a)
		}
	}
	// A selector matching only voice-old still returns the plugin; whether
	// compatible filtering is requested determines success.
	code, _, _ = f.e.run(append([]string{"search", "--voice", "old", "--compatible", "--json"}, f.idxArgs...)...)
	if code != 0 {
		t.Fatalf("search compatible voice old = code %d", code)
	}
	code, out, _ = f.e.run(append([]string{"search", "--voice", "old", "--compatible", "--json"}, f.idxArgs...)...)
	if err := json.Unmarshal([]byte(out), &sr); err != nil {
		t.Fatalf("search compatible old decode: %v", err)
	}

	// Additive JSON fields at plugin and asset level.
	code, out, errOut = f.e.run(append([]string{"search", "custom", "--json"}, f.idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("search custom = code %d out %q err %q", code, out, errOut)
	}
	var rawSearch map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &rawSearch); err != nil {
		t.Fatalf("search custom decode: %v", err)
	}
	for _, key := range []string{"query", "catalog", "plugins"} {
		if _, ok := rawSearch[key]; !ok {
			t.Fatalf("search JSON missing legacy key %q: %s", key, out)
		}
	}
	if err := json.Unmarshal([]byte(out), &sr); err != nil {
		t.Fatalf("search custom typed decode: %v", err)
	}
	e := sr.Plugins[0]
	if e.Engine != "custom" || e.DisplayName != "Catalog custom" || e.License != "MIT" ||
		e.LicenseURL != "https://example.test/plugin-license" || e.LicenseClass != "free" ||
		e.SourceURL != "https://example.test/plugin-source" || e.SourceRevision != "custom-src-1" ||
		e.BuildRecipe != "scripts/build_custom.py" || !e.Compatible || e.HostRequirements == nil ||
		e.Size <= 0 || len(e.Rejected) == 0 || e.AssetCount != 4 || len(e.Assets) != 4 {
		t.Fatalf("search additive fields = %+v", e)
	}
	if e.Voices == nil || len(e.Voices.Items) != 1 || e.Voices.Items[0].Name != "irina" {
		t.Fatalf("search voices = %+v", e.Voices)
	}
	for _, a := range e.Assets {
		if a.HostRequirements == nil || a.Size <= 0 {
			t.Fatalf("asset %s missing additive host/size: %+v", a.ID, a)
		}
	}
	// Legacy search keys are still present in JSON.
	var rawEntry map[string]json.RawMessage
	blob, _ := json.Marshal(e)
	if err := json.Unmarshal(blob, &rawEntry); err != nil {
		t.Fatalf("marshal search entry: %v", err)
	}
	for _, key := range []string{"engine", "display_name", "latest_version", "installed", "managed", "status", "installed_version"} {
		if _, ok := rawEntry[key]; !ok {
			t.Fatalf("search entry missing legacy key %q: %s", key, string(blob))
		}
	}

	// Human search with --assets shows detailed asset rows; without it shows
	// compact names and counts.
	code, out, errOut = f.e.run(append([]string{"search", "custom", "--assets"}, f.idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("search assets human = code %d out %q err %q", code, out, errOut)
	}
	for _, want := range []string{
		"assets (4): Russian Big [ru], English John [en], Unsupported Old Voice [ru], Russian Irina [ru]",
		"voice-extra — English John [voices, 1.0.0",
		"license: CC-BY-4.0", "source: https://example.test/source @ deadbeef",
		"host requirements: os=any arch=any", "compatible: yes", " [free]",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("search --assets output missing %q:\n%s", want, out)
		}
	}
	code, out, errOut = f.e.run(append([]string{"search", "custom"}, f.idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("search human = code %d out %q err %q", code, out, errOut)
	}
	for _, want := range []string{
		"assets (4): Russian Big [ru], English John [en], Unsupported Old Voice [ru], Russian Irina [ru]",
		"voices (1): irina [ru]", "license: MIT", "source: https://example.test/plugin-source @ custom-src-1",
		"host requirements:", "compatible: yes",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("search human output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "voice-extra — English John") {
		t.Fatalf("search human without --assets printed detail rows:\n%s", out)
	}

	// plugin list --available includes catalog plugin and additive fields.
	code, out, errOut = f.e.run(append([]string{"list", "--available", "--json"}, f.idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("list available json = code %d out %q err %q", code, out, errOut)
	}
	var lr pluginmgr.ListResult
	if err := json.Unmarshal([]byte(out), &lr); err != nil {
		t.Fatalf("list decode: %v", err)
	}
	var pl pluginmgr.PluginSummary
	foundCustom := false
	for _, candidate := range lr.Plugins {
		if candidate.Engine == "custom" {
			pl, foundCustom = candidate, true
			break
		}
	}
	if !foundCustom {
		t.Fatalf("list plugins missing custom = %+v", lr.Plugins)
	}
	if pl.Engine != "custom" || !pl.Installed || !pl.Compatible || pl.License != "MIT" ||
		pl.SourceRevision != "custom-src-1" || pl.AssetCount != 4 || len(pl.Assets) != 4 ||
		pl.AvailableVersion != "1.0.0" || pl.HostRequirements == nil || len(pl.Rejected) == 0 {
		t.Fatalf("list additive fields = %+v", pl)
	}
	// Query and filter flags on plugin list.
	code, out, errOut = f.e.run(append([]string{"list", "--available", "--query", "john", "--json"}, f.idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("list query json = code %d out %q err %q", code, out, errOut)
	}
	if err := json.Unmarshal([]byte(out), &lr); err != nil {
		t.Fatalf("list query decode: %v", err)
	}
	if len(lr.Plugins) != 1 {
		t.Fatalf("list query plugins = %+v", lr.Plugins)
	}
	code, out, errOut = f.e.run(append([]string{"list", "--available", "--language", "en", "--json"}, f.idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("list language json = code %d out %q err %q", code, out, errOut)
	}
	if err := json.Unmarshal([]byte(out), &lr); err != nil {
		t.Fatalf("list language decode: %v", err)
	}
	if len(lr.Plugins) != 1 || lr.Plugins[0].AssetCount != 1 || lr.Plugins[0].Assets[0].ID != "voice-extra" {
		t.Fatalf("list language filtered = %+v", lr.Plugins)
	}
	code, out, errOut = f.e.run(append([]string{"list", "--available", "--language", "de", "--json"}, f.idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("list no match json = code %d out %q err %q", code, out, errOut)
	}
	if err := json.Unmarshal([]byte(out), &lr); err != nil {
		t.Fatalf("list no match decode: %v", err)
	}
	if len(lr.Plugins) != 0 {
		t.Fatalf("list language de plugins = %+v", lr.Plugins)
	}
	code, out, errOut = f.e.run(append([]string{"list", "--available", "--assets"}, f.idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("list assets human = code %d out %q err %q", code, out, errOut)
	}
	for _, want := range []string{"assets (4):", "voice-extra — English John [voices, 1.0.0", "compatible: no (unmet: native-legacy: kernel"} {
		if !strings.Contains(out, want) {
			t.Fatalf("list --assets output missing %q:\n%s", want, out)
		}
	}
}

func TestPluginInfoAptStyleAndAdditiveJSON(t *testing.T) {
	f := newCLIWaveFixture(t, "")
	code, out, errOut := f.e.run(append([]string{
		"install", "custom", "--version", "1.0.0", "--no-assets", "--no-check", "--no-reload", "--json",
	}, f.idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("install no assets = code %d out %q err %q", code, out, errOut)
	}

	code, out, errOut = f.e.run(append([]string{"info", "custom"}, f.idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("info human = code %d out %q err %q", code, out, errOut)
	}
	for _, want := range []string{
		"Engine: custom", "Installed: yes", "Available: 1.0.0",
		"Voices:", "Declared voices:",
		"Host:", "Host requirements:", "Compatible: yes",
		"Assets:", "voice-small — Russian Irina",
		"license: CC-BY-4.0", "source: https://example.test/source @ deadbeef",
		"host requirements: os=any arch=any", "compatible: yes",
		"voice-old — Unsupported Old Voice", "compatible: no (unmet: native-legacy: kernel",
		"License & provenance:", "License: MIT — https://example.test/plugin-license [free]",
		"Source: https://example.test/plugin-source @ custom-src-1 (scripts/build_custom.py)",
		"Size:", "Rejected artifacts:", "native-legacy: kernel",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("info output missing %q:\n%s", want, out)
		}
	}
	if got := strings.Count(out, "\n  native-legacy:"); got != 1 {
		t.Fatalf("info rejected artifacts duplicate count = %d:\n%s", got, out)
	}

	code, out, errOut = f.e.run(append([]string{"info", "custom", "--json"}, f.idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("info json = code %d out %q err %q", code, out, errOut)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		t.Fatalf("info json decode: %v", err)
	}
	for _, key := range []string{
		"engine", "installed", "managed", "status", "version", "active_version",
		"manifest", "host", "assets", "catalog", "paths", "ledger",
	} {
		if _, ok := raw[key]; !ok {
			t.Fatalf("info JSON missing legacy key %q: %s", key, out)
		}
	}
	var info pluginmgr.InfoResult
	if err := json.Unmarshal([]byte(out), &info); err != nil {
		t.Fatalf("info typed decode: %v", err)
	}
	if !info.Installed || !info.Managed || info.Engine != "custom" || info.Version != "1.0.0" ||
		info.License != "MIT" ||
		info.LicenseURL != "https://example.test/plugin-license" || info.LicenseClass != "free" ||
		info.SourceURL != "https://example.test/plugin-source" || info.SourceRevision != "custom-src-1" ||
		info.BuildRecipe != "scripts/build_custom.py" || !info.Compatible || info.HostRequirements == nil ||
		info.Size <= 0 || info.AssetCount != 4 || len(info.Assets) != 4 || len(info.Rejected) == 0 {
		t.Fatalf("info additive fields = %+v", info)
	}
	if info.Catalog == nil || len(info.Catalog.Versions) != 1 {
		t.Fatalf("info catalog = %+v", info.Catalog)
	}
	ver := info.Catalog.Versions[0]
	if ver.Version != "1.0.0" || !ver.Compatible || ver.License != "MIT" ||
		ver.SourceRevision != "custom-src-1" || ver.Size <= 0 || ver.HostRequirements == nil ||
		len(ver.Rejected) == 0 {
		t.Fatalf("info catalog version additive fields = %+v", ver)
	}
	if info.Catalog.Selected == nil || info.Catalog.Selected.PluginVersion != "1.0.0" {
		t.Fatalf("info catalog selected = %+v", info.Catalog.Selected)
	}
	byID := assetIDsByID(info.Assets)
	if len(byID) != 4 {
		t.Fatalf("info assets = %d", len(byID))
	}
	for id, av := range byID {
		if av.HostRequirements == nil {
			t.Fatalf("info asset %s host requirements = %+v", id, av.HostRequirements)
		}
		if av.Size <= 0 {
			t.Fatalf("info asset %s size = %d", id, av.Size)
		}
	}
	if old := byID["voice-old"]; old.Compatible || len(old.Unmet) == 0 || len(old.Rejected) == 0 || old.Chosen != nil {
		t.Fatalf("info voice-old view = %+v", old)
	}
	if small := byID["voice-small"]; !small.Compatible || !small.Recommended || small.Chosen == nil {
		t.Fatalf("info voice-small view = %+v", small)
	}
}

func TestPluginHostReqSummaryDirections(t *testing.T) {
	req, err := hostcompat.ParseHostRequirements([]byte(`{"os":"linux","arch":"amd64","libc":{"type":"glibc","min_version":"2.31"},"glibcxx_max":"3.4.25","kernel_min":"5.10","bundled_libs":["libRHVoice.so.5"]}`))
	if err != nil {
		t.Fatalf("parse host requirements: %v", err)
	}
	got := pluginHostReqSummary(&req)
	want := "os=linux arch=amd64 libc=glibc>=2.31 glibcxx>=3.4.25 kernel>=5.10 bundled_libs=libRHVoice.so.5"
	if got != want {
		t.Fatalf("summary = %q, want %q", got, want)
	}
	if strings.Contains(got, "<=") {
		t.Fatalf("summary has wrong comparison direction: %q", got)
	}
}
