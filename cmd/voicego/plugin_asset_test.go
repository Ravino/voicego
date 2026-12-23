package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"voicego/internal/configedit"
	"voicego/internal/hostcompat"
	enginehost "voicego/internal/plugin"
	"voicego/internal/pluginmgr"
)

func cliAssetSchema() *enginehost.PluginConfigSchema {
	return &enginehost.PluginConfigSchema{
		Schema: 1,
		Fields: []enginehost.PluginConfigField{
			{Key: "voice", Type: "string"},
			{Key: "custom_model", Type: "string"},
			{Key: "custom_enabled", Type: "boolean"},
			{Key: "data_path", Type: "string"},
		},
	}
}

func cliAssetManifest() *pluginmgr.ManifestAssets {
	f := false
	return &pluginmgr.ManifestAssets{
		ContractVersion: pluginmgr.AssetContractVersion,
		Kinds: map[string]pluginmgr.ManifestAssetKind{
			"voices": {
				Class:   pluginmgr.AssetClassData,
				Display: pluginmgr.ManifestAssetDisplay{Singular: "voice", Plural: "voices"},
				Binding: pluginmgr.ManifestAssetBinding{
					Requirement: "voices", RuntimeKey: "data_path",
					Root: pluginmgr.BindingRootData, PathPolicy: pluginmgr.PathPolicyComp,
				},
				Layout: pluginmgr.ManifestAssetLayout{Validator: "generic_tree"},
				InstallOptions: &pluginmgr.ManifestInstallOptions{
					Type:                 pluginmgr.AssetOptionObject,
					AdditionalProperties: &f,
					Properties: map[string]pluginmgr.ManifestOptionProperty{
						"model_tag": {
							Type: "string", Enum: json.RawMessage(`["small","large"]`),
							Default: json.RawMessage(`"small"`),
						},
						"enable": {
							Type: "bool", Default: json.RawMessage(`false`),
						},
					},
				},
				Seeds: []pluginmgr.ManifestAssetSeed{
					{RuntimeKey: "custom_model", ValueFrom: "install_option.model_tag"},
					{RuntimeKey: "custom_enabled", ValueFrom: "install_option.enable", OnlyIfOption: "enable"},
				},
			},
		},
	}
}

func cliAssetBundle(t *testing.T, e *pluginTestEnv, version string) string {
	t.Helper()
	path, _ := e.bundle(pluginBundleSpec{
		Engine: "custom", Version: version, Sign: true,
		Template: "voice = \"en\"\n",
		Schema:   cliAssetSchema(),
		Runtime: &pluginmgr.ManifestRuntime{Requirements: []pluginmgr.Requirement{{
			ID: "voices", Kind: "data_dir", ConfigKey: "data_path",
			ProvidedBy: []string{"system", "user", "catalog"},
		}}},
		Assets: cliAssetManifest(),
	})
	return path
}

func cliWriteAssetArchive(t *testing.T, dir, id, version, content string) string {
	t.Helper()
	path := filepath.Join(dir, id+"-"+version+".tar.gz")
	writePluginTarGz(t, path, []pluginTarFile{
		{Name: "model.bin", Data: []byte(content), Mode: 0o644},
		{Name: "meta.json", Data: []byte(`{"version":"` + version + `"}`), Mode: 0o644},
	})
	return path
}

func cliServeAssets(t *testing.T, dir string) string {
	t.Helper()
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	t.Cleanup(srv.Close)
	return srv.URL
}

func cliAssetDescriptor(t *testing.T, id, version, archive, url string, mutate func(*pluginmgr.CatalogAssetDescriptor)) pluginmgr.CatalogAssetDescriptor {
	t.Helper()
	data, err := os.ReadFile(archive)
	if err != nil {
		t.Fatalf("read asset archive: %v", err)
	}
	desc := pluginmgr.CatalogAssetDescriptor{
		ID: id, Kind: "voices", AssetVersion: version,
		RequiresPlugin: ">=1.0.0 <3.0.0", MinVoicego: "2.7.0",
		DisplayName: "Voice " + id, Description: "CLI asset fixture",
		License: "CC-BY-4.0", LicenseURL: "https://example.test/license",
		LicenseClass: "nonfree", SourceURL: "https://example.test/source",
		SourceRevision: "deadbeef", BuildRecipe: "scripts/build_recipe.py",
		InstallPath: id,
		Artifacts: []pluginmgr.CatalogArtifact{{
			Variant: "data", OS: "any", Arch: "any",
			URL: url, SHA256: sha256HexBytes(data),
			Size: int64(len(data)), Format: "tar.gz",
			HostRequirements: hostcompat.HostRequirements{OS: "any", Arch: "any"},
		}},
	}
	if mutate != nil {
		mutate(&desc)
	}
	return desc
}

func cliAssetCatalog(t *testing.T, e *pluginTestEnv, versions map[string]string, descs []pluginmgr.CatalogAssetDescriptor) *pluginmgr.Catalog {
	t.Helper()
	cat := buildPluginCatalog(t, "custom", e.pubB64, versions)
	cp := cat.Plugins["custom"]
	cp.Assets = descs
	cat.Plugins["custom"] = cp
	return cat
}

func cliCatalogArgs(index string, e *pluginTestEnv) []string {
	return []string{"--index", index, "--trust-key", e.trustKeyPath}
}

func cliInstallPluginNoAssets(t *testing.T, e *pluginTestEnv, index string) {
	t.Helper()
	args := append([]string{
		"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload",
		"--no-assets", "--json",
	}, cliCatalogArgs(index, e)...)
	code, out, errOut := e.run(args...)
	if code != 0 {
		t.Fatalf("install plugin = code %d out %q err %q", code, out, errOut)
	}
}

func cliReadAssetLedger(t *testing.T, e *pluginTestEnv, engine string) *pluginmgr.AssetLedger {
	t.Helper()
	ledger, err := pluginmgr.LoadAssetLedger(e.paths, engine)
	if err != nil {
		t.Fatalf("LoadAssetLedger: %v", err)
	}
	return ledger
}

func TestPluginAssetCLIListInstallVerifyRemoveAndSeeds(t *testing.T) {
	e := newPluginTestEnv(t)
	dir := filepath.Join(e.parent, "assets")
	archive := cliWriteAssetArchive(t, dir, "voice-small", "1.0.0", "model-v1")
	base := cliServeAssets(t, dir)
	desc := cliAssetDescriptor(t, "voice-small", "1.0.0", archive, base+"/"+filepath.Base(archive), func(d *pluginmgr.CatalogAssetDescriptor) {
		d.Recommended = true
		d.DisplayName = "Nonfree Voice \x1b[31mRed\x1b[0m"
		// Add an incompatible native variant so list/info display rejected
		// reasons with the probed host profile.
		d.Artifacts = append(d.Artifacts, pluginmgr.CatalogArtifact{
			Variant: "native-legacy", OS: "linux", Arch: runtime.GOARCH,
			URL: base + "/" + filepath.Base(archive), SHA256: d.Artifacts[0].SHA256,
			Size: d.Artifacts[0].Size, Format: "tar.gz",
			HostRequirements: hostcompat.HostRequirements{
				OS: "linux", Arch: runtime.GOARCH, KernelMin: "99.0",
				BundledLibs: []string{},
			},
		})
	})
	bundle := cliAssetBundle(t, e, "1.0.0")
	index := e.catalog(cliAssetCatalog(t, e, map[string]string{"1.0.0": bundle}, []pluginmgr.CatalogAssetDescriptor{desc}), true)
	idxArgs := cliCatalogArgs(index, e)
	cliInstallPluginNoAssets(t, e, index)

	// list --json exposes host profile, mandatory license/provenance fields,
	// chosen artifact and rejected variants.
	code, out, errOut := e.run(append([]string{"asset", "list", "custom", "--json"}, idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("asset list json = code %d out %q err %q", code, out, errOut)
	}
	var listed pluginmgr.AssetListResult
	if err := json.Unmarshal([]byte(out), &listed); err != nil {
		t.Fatalf("asset list JSON: %v\n%s", err, out)
	}
	if len(listed.Assets) != 1 {
		t.Fatalf("asset list = %+v", listed)
	}
	v := listed.Assets[0]
	if v.ID != "voice-small" || !v.Recommended || v.License != "CC-BY-4.0" ||
		v.LicenseURL != "https://example.test/license" || v.LicenseClass != "nonfree" ||
		v.SourceURL != "https://example.test/source" || v.SourceRevision != "deadbeef" ||
		v.BuildRecipe != "scripts/build_recipe.py" {
		t.Fatalf("listed asset metadata = %+v", v)
	}
	if v.Chosen == nil || v.Chosen.Variant != "data" {
		t.Fatalf("chosen artifact = %+v", v.Chosen)
	}
	foundRejected := false
	for _, r := range v.Rejected {
		if r.Variant == "native-legacy" && len(r.Unmet) > 0 && strings.Contains(strings.Join(r.Unmet, ","), "kernel") {
			foundRejected = true
		}
	}
	if !foundRejected {
		t.Fatalf("rejected variants = %+v", v.Rejected)
	}

	// Text output displays the same host/chosen/rejected/license data and
	// strips terminal controls from untrusted catalog text.
	code, out, errOut = e.run(append([]string{"asset", "list", "custom"}, idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("asset list text = code %d out %q err %q", code, out, errOut)
	}
	for _, want := range []string{
		"Host:", "voice-small", "recommended", "license: CC-BY-4.0",
		"https://example.test/license [nonfree]", "source: https://example.test/source",
		"deadbeef", "chosen: any/any data tar.gz", "rejected: native-legacy",
		"kernel",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("asset list text missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "\x1b") {
		t.Fatalf("asset list text leaked terminal escape: %q", out)
	}
	if strings.Contains(out, "rejected: data") {
		t.Fatalf("asset list text printed chosen variant as rejected:\n%s", out)
	}

	// Install with options seeds absent keys and prints the one-time seed
	// result plus host/chosen/rejected diagnostics.
	code, out, errOut = e.run(append([]string{
		"asset", "install", "custom", "voice-small",
		"--install-option", "model_tag=large", "--install-option", "enable=true",
		"--no-reload",
	}, idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("asset install = code %d out %q err %q", code, out, errOut)
	}
	if strings.Contains(out, "rejected: data") {
		t.Fatalf("asset install text printed chosen variant as rejected:\n%s", out)
	}
	for _, want := range []string{
		"Host:", "voice-small", "chosen: any/any data", "rejected: native-legacy",
		"Seeds applied (one-time, absent keys only):", "custom_model = large",
		"custom_enabled = true", "runtime config: existing values untouched",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("asset install output missing %q:\n%s", want, out)
		}
	}
	cfgPath := e.paths.EngineConfigPath("custom")
	assetPath := filepath.Join(e.paths.EngineDataDir("custom"), "voice-small")
	cfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read seeded config: %v", err)
	}
	if !strings.Contains(string(cfg), `custom_model = "large"`) || !strings.Contains(string(cfg), "custom_enabled = true") {
		t.Fatalf("seeded config = %q", cfg)
	}
	model, err := os.ReadFile(filepath.Join(assetPath, "model.bin"))
	if err != nil || string(model) != "model-v1" {
		t.Fatalf("installed model = %q err %v", model, err)
	}
	ledger := cliReadAssetLedger(t, e, "custom")
	if entry := ledger.Assets["voice-small"]; entry == nil || entry.AssetVersion != "1.0.0" {
		t.Fatalf("ledger = %+v", ledger)
	}

	// plugin info displays the host profile and the catalog asset metadata
	// (license/provenance, chosen and rejected variants) with controls stripped.
	code, out, errOut = e.run(append([]string{"info", "custom"}, idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("plugin info = code %d out %q err %q", code, out, errOut)
	}
	for _, want := range []string{
		"Host:", "Assets:", "voice-small", "license: CC-BY-4.0",
		"https://example.test/license [nonfree]", "source: https://example.test/source",
		"deadbeef", "chosen: any/any data", "rejected: native-legacy",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("plugin info missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "\x1b") {
		t.Fatalf("plugin info leaked terminal escape: %q", out)
	}
	if strings.Contains(out, "rejected: data") {
		t.Fatalf("plugin info printed chosen variant as rejected:\n%s", out)
	}

	// Verify installed tree (exit 0), then detect tampering (exit 5 modified).
	code, out, errOut = e.run("asset", "verify", "custom")
	if code != 0 || errOut != "" || !strings.Contains(out, `voice-small\tok`) {
		t.Fatalf("verify installed = code %d out %q err %q", code, out, errOut)
	}
	if err := os.WriteFile(filepath.Join(assetPath, "model.bin"), []byte("tampered"), 0o644); err != nil {
		t.Fatalf("tamper asset: %v", err)
	}
	code, out, errOut = e.run("asset", "verify", "custom")
	if code != configedit.ExitConflict || !strings.Contains(out, `voice-small\tmodified`) {
		t.Fatalf("verify modified = code %d out %q err %q", code, out, errOut)
	}

	// Modified tree removal requires --force; conflict leaves tree and config
	// intact, forced removal deletes only the managed tree and ledger.
	cfgTampered, _ := os.ReadFile(cfgPath)
	code, _, errOut = e.run(append([]string{
		"asset", "remove", "custom", "voice-small", "--no-reload",
	}, idxArgs...)...)
	if code != configedit.ExitConflict {
		t.Fatalf("remove modified without force = code %d err %q", code, errOut)
	}
	if _, err := os.Stat(filepath.Join(assetPath, "model.bin")); err != nil {
		t.Fatalf("conflict removed modified tree: %v", err)
	}
	code, out, errOut = e.run(append([]string{
		"asset", "remove", "custom", "voice-small", "--force", "--no-reload",
	}, idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("force remove = code %d out %q err %q", code, out, errOut)
	}
	if _, err := os.Stat(assetPath); !os.IsNotExist(err) {
		t.Fatalf("force remove left asset tree: %v", err)
	}
	if _, err := os.Stat(pluginmgr.AssetLedgerPath(e.paths, "custom")); !os.IsNotExist(err) {
		t.Fatalf("force remove left asset ledger: %v", err)
	}
	cfgAfter, _ := os.ReadFile(cfgPath)
	if string(cfgAfter) != string(cfgTampered) || !strings.Contains(string(cfgAfter), `custom_model = "large"`) {
		t.Fatalf("asset remove changed runtime config: before %q after %q", cfgTampered, cfgAfter)
	}
}

func TestPluginAssetCLISelectionConfirmationAndUpdate(t *testing.T) {
	e := newPluginTestEnv(t)
	dir := filepath.Join(e.parent, "assets")
	archiveSmall := cliWriteAssetArchive(t, dir, "voice-small", "1.0.0", "model-v1")
	archiveExtra := cliWriteAssetArchive(t, dir, "voice-extra", "1.0.0", "extra-v1")
	base := cliServeAssets(t, dir)
	small := cliAssetDescriptor(t, "voice-small", "1.0.0", archiveSmall, base+"/"+filepath.Base(archiveSmall), func(d *pluginmgr.CatalogAssetDescriptor) {
		d.Recommended = true
	})
	extra := cliAssetDescriptor(t, "voice-extra", "1.0.0", archiveExtra, base+"/"+filepath.Base(archiveExtra), func(d *pluginmgr.CatalogAssetDescriptor) {
		d.LicenseClass = "unknown"
	})
	bundle1 := cliAssetBundle(t, e, "1.0.0")
	index1 := e.catalog(cliAssetCatalog(t, e, map[string]string{"1.0.0": bundle1},
		[]pluginmgr.CatalogAssetDescriptor{small, extra}), true)
	idx1 := cliCatalogArgs(index1, e)

	// Interactive install previews the recommended assets; declining aborts
	// without touching assets, ledger or config.
	ttyDecline := e.baseOptions()
	ttyDecline.StdinTTY, ttyDecline.StdoutTTY = true, true
	ttyDecline.In = strings.NewReader("n\n")
	code, out, errOut := e.runOpts(ttyDecline, append([]string{
		"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload",
	}, idx1...)...)
	if code != configedit.ExitOperational || !strings.Contains(out, "aborted") {
		t.Fatalf("declined install = code %d out %q err %q", code, out, errOut)
	}
	if !strings.Contains(out, "Asset plan for custom") || !strings.Contains(out, "voice-small") ||
		!strings.Contains(out, "runtime config: existing values untouched") {
		t.Fatalf("install preview output = %q", out)
	}
	cfgPath := e.paths.EngineConfigPath("custom")
	assetPath := filepath.Join(e.paths.EngineDataDir("custom"), "voice-small")
	if _, err := os.Stat(assetPath); !os.IsNotExist(err) {
		t.Fatalf("declined install created asset tree: %v", err)
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Fatalf("declined install created runtime config: %v", err)
	}
	if _, err := os.Stat(pluginmgr.AssetLedgerPath(e.paths, "custom")); !os.IsNotExist(err) {
		t.Fatalf("declined install created asset ledger: %v", err)
	}

	// Accepting installs only recommended (nonfree allowed) and seeds defaults.
	ttyAccept := e.baseOptions()
	ttyAccept.StdinTTY, ttyAccept.StdoutTTY = true, true
	ttyAccept.In = strings.NewReader("y\n")
	code, out, errOut = e.runOpts(ttyAccept, append([]string{
		"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload",
	}, idx1...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("accepted install = code %d out %q err %q", code, out, errOut)
	}
	if !strings.Contains(out, "Install the selected assets?") || !strings.Contains(out, "Assets:") ||
		!strings.Contains(out, "custom_model = small") {
		t.Fatalf("accepted install output = %q", out)
	}
	ledger := cliReadAssetLedger(t, e, "custom")
	if len(ledger.Assets) != 1 || ledger.Assets["voice-small"] == nil {
		t.Fatalf("accepted install ledger = %+v", ledger)
	}

	// Non-interactive selection without ids or --yes is a usage error; --yes
	// installs all (including unknown license class) with no consent gate.
	code, _, errOut = e.run(append([]string{"asset", "install", "custom", "--all", "--no-reload"}, idx1...)...)
	if code != configedit.ExitUsage || !strings.Contains(errOut, "non-interactive asset install selection requires explicit ids or --yes") {
		t.Fatalf("non-interactive --all = code %d err %q", code, errOut)
	}
	code, out, errOut = e.run(append([]string{
		"asset", "install", "custom", "--all", "--yes", "--no-reload", "--json",
	}, idx1...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("--all --yes = code %d out %q err %q", code, out, errOut)
	}
	var allRes pluginmgr.AssetResult
	if err := json.Unmarshal([]byte(out), &allRes); err != nil {
		t.Fatalf("install all JSON: %v\n%s", err, out)
	}
	if len(allRes.Assets) != 2 {
		t.Fatalf("install all result = %+v", allRes)
	}
	ledger = cliReadAssetLedger(t, e, "custom")
	if ledger.Assets["voice-extra"] == nil || ledger.Assets["voice-extra"].LicenseClass != "unknown" {
		t.Fatalf("unknown license asset not installed: %+v", ledger.Assets)
	}
	cfgBefore, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read seeded config: %v", err)
	}
	if !strings.Contains(string(cfgBefore), `custom_model = "small"`) {
		t.Fatalf("config after --all = %q", cfgBefore)
	}

	// Publish asset 2.0.0 and plugin 2.0.0. Asset update --check is dry-run;
	// explicit-id update replaces the tree and leaves runtime config intact.
	archiveSmall2 := cliWriteAssetArchive(t, dir, "voice-small", "2.0.0", "model-v2")
	small2 := cliAssetDescriptor(t, "voice-small", "2.0.0", archiveSmall2, base+"/"+filepath.Base(archiveSmall2), func(d *pluginmgr.CatalogAssetDescriptor) {
		d.Recommended = true
	})
	bundle2 := cliAssetBundle(t, e, "2.0.0")
	index2 := e.catalog(cliAssetCatalog(t, e, map[string]string{
		"1.0.0": bundle1, "2.0.0": bundle2,
	}, []pluginmgr.CatalogAssetDescriptor{small2}), true)
	idx2 := cliCatalogArgs(index2, e)

	code, out, errOut = e.run(append([]string{
		"asset", "update", "custom", "voice-small", "--check", "--json",
	}, idx2...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("asset update check = code %d out %q err %q", code, out, errOut)
	}
	var checkRes pluginmgr.AssetResult
	if err := json.Unmarshal([]byte(out), &checkRes); err != nil {
		t.Fatalf("update check JSON: %v\n%s", err, out)
	}
	if !checkRes.DryRun || checkRes.Changed || len(checkRes.Assets) != 1 || checkRes.Assets[0].Action != "update" {
		t.Fatalf("update check result = %+v", checkRes)
	}
	if got, _ := os.ReadFile(filepath.Join(assetPath, "model.bin")); string(got) != "model-v1" {
		t.Fatalf("update check modified tree: %q", got)
	}
	code, _, errOut = e.run(append([]string{"asset", "update", "custom", "--all", "--no-reload"}, idx2...)...)
	if code != configedit.ExitUsage || !strings.Contains(errOut, "non-interactive asset update selection requires explicit ids or --yes") {
		t.Fatalf("non-interactive update --all = code %d err %q", code, errOut)
	}
	code, out, errOut = e.run(append([]string{
		"asset", "update", "custom", "voice-small", "--no-reload",
	}, idx2...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("asset update = code %d out %q err %q", code, out, errOut)
	}
	if strings.Contains(out, "Seeds applied") {
		t.Fatalf("asset update re-applied seeds:\n%s", out)
	}
	if got, _ := os.ReadFile(filepath.Join(assetPath, "model.bin")); string(got) != "model-v2" {
		t.Fatalf("updated tree = %q", got)
	}
	cfgAfter, _ := os.ReadFile(cfgPath)
	if string(cfgAfter) != string(cfgBefore) {
		t.Fatalf("asset update changed runtime config: before %q after %q", cfgBefore, cfgAfter)
	}
	ledger = cliReadAssetLedger(t, e, "custom")
	if ledger.Assets["voice-small"].AssetVersion != "2.0.0" {
		t.Fatalf("ledger after update = %+v", ledger.Assets["voice-small"])
	}

	// Engine-only plugin update does not refresh assets; --refresh-assets
	// updates them. Catalog asset 3.0.0 is published for the refresh.
	archiveSmall3 := cliWriteAssetArchive(t, dir, "voice-small", "3.0.0", "model-v3")
	small3 := cliAssetDescriptor(t, "voice-small", "3.0.0", archiveSmall3, base+"/"+filepath.Base(archiveSmall3), func(d *pluginmgr.CatalogAssetDescriptor) {
		d.Recommended = true
	})
	index3 := e.catalog(cliAssetCatalog(t, e, map[string]string{
		"1.0.0": bundle1, "2.0.0": bundle2,
	}, []pluginmgr.CatalogAssetDescriptor{small3}), true)
	idx3 := cliCatalogArgs(index3, e)
	code, out, errOut = e.run(append([]string{
		"update", "custom", "--no-check", "--no-reload", "--json",
	}, idx3...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("engine-only update = code %d out %q err %q", code, out, errOut)
	}
	if got, _ := os.ReadFile(filepath.Join(assetPath, "model.bin")); string(got) != "model-v2" {
		t.Fatalf("engine-only update changed asset tree: %q", got)
	}
	ledger = cliReadAssetLedger(t, e, "custom")
	if ledger.Assets["voice-small"].AssetVersion != "2.0.0" {
		t.Fatalf("engine-only update changed asset ledger = %+v", ledger.Assets["voice-small"])
	}
	code, out, errOut = e.run(append([]string{
		"update", "custom", "--refresh-assets", "--yes", "--no-check", "--no-reload",
	}, idx3...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("update --refresh-assets = code %d out %q err %q", code, out, errOut)
	}
	if got, _ := os.ReadFile(filepath.Join(assetPath, "model.bin")); string(got) != "model-v3" {
		t.Fatalf("refresh-assets tree = %q", got)
	}
	cfgAfterRefresh, _ := os.ReadFile(cfgPath)
	if string(cfgAfterRefresh) != string(cfgBefore) {
		t.Fatalf("refresh assets changed runtime config: %q", cfgAfterRefresh)
	}

	// Purge of a schema-2 plugin removes assets and plugin state but preserves
	// runtime config.
	code, out, errOut = e.run("remove", "custom", "--purge", "--force", "--yes", "--no-reload", "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("remove --purge = code %d out %q err %q", code, out, errOut)
	}
	if _, err := os.Stat(assetPath); !os.IsNotExist(err) {
		t.Fatalf("purge left asset tree: %v", err)
	}
	if _, err := os.Stat(pluginmgr.AssetLedgerPath(e.paths, "custom")); !os.IsNotExist(err) {
		t.Fatalf("purge left asset ledger: %v", err)
	}
	cfgAfterPurge, err := os.ReadFile(cfgPath)
	if err != nil || string(cfgAfterPurge) != string(cfgBefore) {
		t.Fatalf("purge changed runtime config: %q err %v", cfgAfterPurge, err)
	}
}

func TestPluginAssetCLIV1CoexistenceAndUnsignedRefusal(t *testing.T) {
	e := newPluginTestEnv(t)
	dir := filepath.Join(e.parent, "assets")
	archive := cliWriteAssetArchive(t, dir, "voice-small", "1.0.0", "model-v1")
	base := cliServeAssets(t, dir)
	desc := cliAssetDescriptor(t, "voice-small", "1.0.0", archive, base+"/"+filepath.Base(archive), nil)
	bundle := cliAssetBundle(t, e, "1.0.0")
	cat := cliAssetCatalog(t, e, map[string]string{"1.0.0": bundle}, []pluginmgr.CatalogAssetDescriptor{desc})
	index := e.catalog(cat, true)

	// Freeze a legacy plugin-index.json(.sig) beside the v2 catalog. New code
	// reads only plugin-index-v2.json and never rewrites the frozen files.
	v1Path := filepath.Join(filepath.Dir(index), "plugin-index.json")
	v1SigPath := v1Path + ".sig"
	oldIndex := []byte(`{"schema_version":1,"frozen":true}` + "\n")
	oldSig := []byte("frozen-v1-signature\n")
	writeTestFixture(t, v1Path, oldIndex, 0o644)
	writeTestFixture(t, v1SigPath, oldSig, 0o644)

	cliInstallPluginNoAssets(t, e, index)
	code, out, errOut := e.run(append([]string{
		"asset", "install", "custom", "voice-small", "--no-reload", "--json",
	}, cliCatalogArgs(index, e)...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("v2 install with v1 present = code %d out %q err %q", code, out, errOut)
	}
	gotV1, _ := os.ReadFile(v1Path)
	gotSig, _ := os.ReadFile(v1SigPath)
	if string(gotV1) != string(oldIndex) || string(gotSig) != string(oldSig) {
		t.Fatalf("frozen v1 catalog files changed: index %q sig %q", gotV1, gotSig)
	}
	if _, err := os.Stat(filepath.Join(e.paths.EngineDataDir("custom"), "voice-small", "model.bin")); err != nil {
		t.Fatalf("v2 asset not installed beside frozen v1 catalog: %v", err)
	}

	// An unsigned catalog cannot supply asset downloads even with
	// --allow-unsigned; use a fresh environment so no asset is installed.
	e2 := newPluginTestEnv(t)
	fileBundle := cliAssetBundle(t, e2, "1.0.0")
	unsignedIndex := e2.catalog(cliAssetCatalog(t, e2, map[string]string{"1.0.0": fileBundle},
		[]pluginmgr.CatalogAssetDescriptor{desc}), false)
	code, out, errOut = e2.run("install", "--file", fileBundle, "--trust-key", e2.trustKeyPath, "--no-check", "--no-reload", "--json")
	if code != 0 {
		t.Fatalf("install schema2 bundle = code %d out %q err %q", code, out, errOut)
	}
	code, out, errOut = e2.run("asset", "install", "custom", "voice-small", "--allow-unsigned",
		"--index", unsignedIndex, "--trust-key", e2.trustKeyPath, "--no-reload")
	if code != configedit.ExitValidation || !strings.Contains(errOut, "unsigned or unverified catalog") {
		t.Fatalf("unsigned asset download = code %d out %q err %q", code, out, errOut)
	}
	if _, err := os.Stat(pluginmgr.AssetLedgerPath(e2.paths, "custom")); !os.IsNotExist(err) {
		t.Fatalf("unsigned download left asset ledger: %v", err)
	}
}

func TestPluginAssetCLIGenericInstallFlagsAndUsage(t *testing.T) {
	e := newPluginTestEnv(t)
	dir := filepath.Join(e.parent, "assets")
	archiveA := cliWriteAssetArchive(t, dir, "voice-small", "1.0.0", "model-a")
	archiveB := cliWriteAssetArchive(t, dir, "voice-extra", "1.0.0", "model-b")
	base := cliServeAssets(t, dir)
	a := cliAssetDescriptor(t, "voice-small", "1.0.0", archiveA, base+"/"+filepath.Base(archiveA), nil)
	b := cliAssetDescriptor(t, "voice-extra", "1.0.0", archiveB, base+"/"+filepath.Base(archiveB), nil)
	bundle := cliAssetBundle(t, e, "1.0.0")
	index := e.catalog(cliAssetCatalog(t, e, map[string]string{"1.0.0": bundle},
		[]pluginmgr.CatalogAssetDescriptor{a, b}), true)
	idxArgs := cliCatalogArgs(index, e)

	// Explicit generic install flags select one asset by id and apply
	// install options as one-time absent-key seeds.
	code, out, errOut := e.run(append([]string{
		"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload",
		"--asset", "voice-small", "--install-option", "model_tag=large",
		"--install-option", "enable=true", "--json",
	}, idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("plugin install --asset = code %d out %q err %q", code, out, errOut)
	}
	ledger := cliReadAssetLedger(t, e, "custom")
	if len(ledger.Assets) != 1 || ledger.Assets["voice-small"] == nil || ledger.Assets["voice-extra"] != nil {
		t.Fatalf("ledger after --asset = %+v", ledger)
	}
	cfg, err := os.ReadFile(e.paths.EngineConfigPath("custom"))
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if !strings.Contains(string(cfg), `custom_model = "large"`) || !strings.Contains(string(cfg), "custom_enabled = true") {
		t.Fatalf("seeded config = %q", cfg)
	}

	// Conflicting selection flags are usage errors (exit 2).
	code, _, errOut = e.run(append([]string{
		"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload",
		"--asset", "voice-small", "--no-assets",
	}, idxArgs...)...)
	if code != configedit.ExitUsage || !strings.Contains(errOut, "--no-assets cannot be combined") {
		t.Fatalf("--asset with --no-assets = code %d err %q", code, errOut)
	}
	code, _, errOut = e.run(append([]string{
		"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload",
		"--asset-kind", "voices", "--all-assets",
	}, idxArgs...)...)
	if code != configedit.ExitUsage {
		t.Fatalf("--asset-kind with --all-assets = code %d err %q", code, errOut)
	}

	// A fresh environment can select by kind.
	e2 := newPluginTestEnv(t)
	bundle2 := cliAssetBundle(t, e2, "1.0.0")
	index2 := e2.catalog(cliAssetCatalog(t, e2, map[string]string{"1.0.0": bundle2},
		[]pluginmgr.CatalogAssetDescriptor{a, b}), true)
	code, out, errOut = e2.run(append([]string{
		"install", "custom", "--version", "1.0.0", "--no-check", "--no-reload",
		"--asset-kind", "voices", "--yes", "--json",
	}, cliCatalogArgs(index2, e2)...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("plugin install --asset-kind = code %d out %q err %q", code, out, errOut)
	}
	ledger2 := cliReadAssetLedger(t, e2, "custom")
	if len(ledger2.Assets) != 2 || ledger2.Assets["voice-small"] == nil || ledger2.Assets["voice-extra"] == nil {
		t.Fatalf("ledger after --asset-kind = %+v", ledger2)
	}
}
