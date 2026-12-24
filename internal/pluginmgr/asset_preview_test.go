package pluginmgr

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"voicego/internal/configedit"
)

func assertPreviewNoWrites(t *testing.T, e *testEnv, engine, version string) {
	t.Helper()
	for _, p := range []string{
		e.versionDir(engine, version),
		e.symlink(engine),
		e.dropIn(engine),
		e.ledgerPath(engine),
		AssetLedgerPath(e.paths, engine),
		e.paths.EngineDataDir(engine),
		e.paths.EngineConfigPath(engine),
	} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Fatalf("dry-run wrote %s (err=%v), want absent", p, err)
		}
	}
	if entries, err := os.ReadDir(e.paths.DownloadsDir()); err == nil && len(entries) != 0 {
		t.Fatalf("dry-run left downloads in %s: %v", e.paths.DownloadsDir(), entries)
	}
}

func previewSeedValue(seeds []AssetSeedView, key string) (any, bool) {
	for _, s := range seeds {
		if s.RuntimeKey == key {
			return s.Value, true
		}
	}
	return nil, false
}

func TestInstallDryRunPreviewResolvesOptionsAndSeeds(t *testing.T) {
	cases := []struct {
		name     string
		options  map[string]string
		wantTag  any
		wantEnab any
	}{
		{name: "explicit_override", options: map[string]string{"model_tag": "large"}, wantTag: "large", wantEnab: false},
		{name: "defaults", options: nil, wantTag: "small", wantEnab: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newGenericAssetWorld(t, "1.0.0", "voice-small", "1.0.0", func(d *CatalogAssetDescriptor) {
				d.Recommended = true
			})
			mgr := w.manager()
			res, err := mgr.Install(t.Context(), InstallRequest{
				Name: "custom", Version: "1.0.0", Recommended: true,
				AssetOptions: tc.options, DryRun: true, Yes: true,
			})
			requireNoError(t, err, "fresh catalog dry-run preview")
			if !res.DryRun || res.Plan == nil || res.Changed {
				t.Fatalf("dry-run result = %+v", res)
			}
			if len(res.Plan.Assets) != 1 {
				t.Fatalf("plan assets = %+v, want one", res.Plan.Assets)
			}
			asset := res.Plan.Assets[0]
			if asset.ID != "voice-small" || asset.Action != "install" {
				t.Fatalf("plan asset = %+v", asset)
			}
			if got := asset.InstallOptions["model_tag"]; got != tc.wantTag {
				t.Fatalf("plan model_tag = %#v, want %#v", got, tc.wantTag)
			}
			if got := asset.InstallOptions["enable"]; got != tc.wantEnab {
				t.Fatalf("plan enable = %#v, want %#v", got, tc.wantEnab)
			}
			if v, ok := previewSeedValue(res.Plan.AssetSeeds, "custom_model"); !ok || v != tc.wantTag {
				t.Fatalf("plan seeds = %+v, want custom_model=%v", res.Plan.AssetSeeds, tc.wantTag)
			}
			if _, ok := previewSeedValue(res.Plan.AssetSeeds, "custom_enabled"); ok {
				t.Fatalf("plan seeded disabled enable option: %+v", res.Plan.AssetSeeds)
			}
			for _, w := range res.Warnings {
				if strings.Contains(w, "deferred") {
					t.Fatalf("unexpected deferred preview warning: %q", w)
				}
			}
			assertPreviewNoWrites(t, w.e, "custom", "1.0.0")
		})
	}
}

func TestInstallDryRunPreviewRejectsInvalidOptions(t *testing.T) {
	cases := []struct {
		name    string
		options map[string]string
		want    string
	}{
		{name: "unknown", options: map[string]string{"bogus": "1"}, want: `unknown install option "bogus"`},
		{name: "wrong_bool_type", options: map[string]string{"enable": "yes"}, want: "install option enable must be true or false"},
		{name: "enum_out_of_range", options: map[string]string{"model_tag": "medium"}, want: "model_tag"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newGenericAssetWorld(t, "1.0.0", "voice-small", "1.0.0", func(d *CatalogAssetDescriptor) {
				d.Recommended = true
			})
			mgr := w.manager()
			_, err := mgr.Install(t.Context(), InstallRequest{
				Name: "custom", Version: "1.0.0", Recommended: true,
				AssetOptions: tc.options, DryRun: true, Yes: true,
			})
			if err == nil {
				t.Fatalf("dry-run accepted invalid option %v", tc.options)
			}
			assertExitCode(t, err, configedit.ExitValidation)
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
			assertPreviewNoWrites(t, w.e, "custom", "1.0.0")
		})
	}
}

func TestInstallDryRunPreviewRequiredOption(t *testing.T) {
	w := newRequiredOptionWorld(t)
	_, err := w.mgr.Install(t.Context(), InstallRequest{
		Name: "custom", Version: "1.0.0", Recommended: true, DryRun: true, Yes: true,
	})
	if err == nil {
		t.Fatal("dry-run accepted missing required install option")
	}
	assertExitCode(t, err, configedit.ExitValidation)
	if !strings.Contains(err.Error(), `install option "model_tag" is required`) {
		t.Fatalf("error = %v, want required option message", err)
	}
	assertPreviewNoWrites(t, w.e, "custom", "1.0.0")

	res, err := w.mgr.Install(t.Context(), InstallRequest{
		Name: "custom", Version: "1.0.0", Recommended: true,
		AssetOptions: map[string]string{"model_tag": "large"}, DryRun: true, Yes: true,
	})
	requireNoError(t, err, "dry-run required option supplied")
	if len(res.Plan.Assets) != 1 || res.Plan.Assets[0].InstallOptions["model_tag"] != "large" {
		t.Fatalf("plan = %+v", res.Plan.Assets)
	}
	if v, ok := previewSeedValue(res.Plan.AssetSeeds, "custom_model"); !ok || v != "large" {
		t.Fatalf("plan seeds = %+v, want custom_model=large", res.Plan.AssetSeeds)
	}
	assertPreviewNoWrites(t, w.e, "custom", "1.0.0")
}

func TestInstallDryRunPreviewDefersWhenBundleUnavailable(t *testing.T) {
	e := newTestEnv(t)
	bundle, _ := e.bundle(bundleSpec{
		Engine: "custom", Version: "1.0.0", Sign: true,
		Template: "voice = \"en\"\n", Schema: genericSchema(), Assets: genericAssetsManifest(), Runtime: genericRuntime(),
	})
	assetsDir := filepath.Join(e.parent, "assets")
	archive := filepath.Join(assetsDir, "voice-small-1.0.0.tar.gz")
	writeTarGzFixture(t, archive, []tarFixtureFile{
		{Name: "model.bin", Data: []byte("model-v1"), Mode: 0o644},
		{Name: "meta.json", Data: []byte(`{"version":"1.0.0"}`), Mode: 0o644},
	})
	base := serveFixtureAssets(t, assetsDir)
	desc := genericAssetDescriptor(t, "voice-small", "1.0.0", archive, base+"/"+filepath.Base(archive), func(d *CatalogAssetDescriptor) {
		d.Recommended = true
	})
	cat := buildCatalogFixture(t, catalogPluginSpec{
		Key: "custom", PublisherKey: e.pubB64, SourceRepo: "https://example.test/repo",
		Versions: map[string]string{"1.0.0": bundle},
		Assets:   []CatalogAssetDescriptor{desc},
		Mutate: func(cp *CatalogPlugin) {
			cv := cp.Versions["1.0.0"]
			for i := range cv.Assets {
				cv.Assets[i].URL = "http://127.0.0.1:1/unreachable-bundle.tar.gz"
			}
			cp.Versions["1.0.0"] = cv
		},
	})
	index, _, _ := e.catalog(cat, true)
	mgr := catalogMgr(e, index, func(o *Options) { o.Host = genericTestHost() })
	res, err := mgr.Install(t.Context(), InstallRequest{
		Name: "custom", Version: "1.0.0", Recommended: true, DryRun: true, Yes: true,
	})
	requireNoError(t, err, "dry-run with unavailable bundle metadata")
	if len(res.Plan.Assets) != 1 || res.Plan.Assets[0].ID != "voice-small" {
		t.Fatalf("fallback plan assets = %+v", res.Plan.Assets)
	}
	found := false
	for _, warning := range res.Warnings {
		if strings.Contains(warning, "dry-run preview:") && strings.Contains(warning, "deferred") {
			found = true
		}
	}
	if !found {
		t.Fatalf("fallback warnings = %v, want explicit deferral warning", res.Warnings)
	}
	assertPreviewNoWrites(t, e, "custom", "1.0.0")
}

// TestInstallDryRunPreviewBundledPrecondition guards fresh-install dry-run
// planning: requirement preflight must see the verified bundle's staged files
// exactly like a real install, otherwise bundled libraries fail with an empty
// plugin directory even though the same bundle installs successfully.
func TestInstallDryRunPreviewBundledPrecondition(t *testing.T) {
	e := newTestEnv(t)
	rt := &ManifestRuntime{Requirements: []Requirement{
		{ID: "native_lib", Kind: "library", ProvidedBy: []string{"bundled"}, BundledPath: "lib/libFixture.so.5"},
		{ID: "voices", Kind: "data_dir", ConfigKey: "data_path", ProvidedBy: []string{"system", "user", "catalog"}},
	}}
	bundle, _ := e.bundle(bundleSpec{
		Engine: "custom", Version: "1.0.0", Sign: true,
		Template: "voice = \"en\"\n", Schema: genericSchema(),
		Assets: genericAssetsManifest(), Runtime: rt,
		Extras: map[string]tarFixtureFile{
			"lib/libFixture.so.5": {Data: []byte("bundled library"), Mode: 0o644},
		},
	})
	archive := filepath.Join(e.parent, "assets", "voices-1.0.0.tar.gz")
	writeTarGzFixture(t, archive, []tarFixtureFile{
		{Name: "model.bin", Data: []byte("model-1"), Mode: 0o644},
	})
	base := serveFixtureAssets(t, filepath.Join(e.parent, "assets"))
	desc := genericAssetDescriptor(t, "voices", "1.0.0", archive, base+"/"+filepath.Base(archive), func(d *CatalogAssetDescriptor) {
		d.Recommended = true
	})
	cat := buildCatalogFixture(t, catalogPluginSpec{
		Key: "custom", PublisherKey: e.pubB64, SourceRepo: "https://example.test/repo",
		Versions: map[string]string{"1.0.0": bundle},
		Assets:   []CatalogAssetDescriptor{desc},
	})
	idx, _, _ := e.catalog(cat, true)
	mgr := catalogMgr(e, idx, func(o *Options) { o.Host = genericTestHost() })
	res, err := mgr.Install(t.Context(), InstallRequest{
		Name: "custom", Version: "1.0.0", Recommended: true, DryRun: true, Yes: true,
	})
	requireNoError(t, err, "fresh catalog dry-run with bundled and data requirements")
	if !res.DryRun || res.Plan == nil || res.Changed {
		t.Fatalf("dry-run result = %+v", res)
	}
	if len(res.Plan.Assets) != 1 {
		t.Fatalf("plan assets = %+v, want one", res.Plan.Assets)
	}
	asset := res.Plan.Assets[0]
	if asset.ID != "voices" || asset.Action != "install" || asset.Installed {
		t.Fatalf("plan asset = %+v", asset)
	}
	var bundledOK bool
	for _, req := range res.Requirements.Requirements {
		if req.ID == "native_lib" && req.Satisfied && req.Detail == "bundled" {
			bundledOK = true
		}
	}
	if !bundledOK {
		t.Fatalf("requirements = %+v, want bundled native_lib satisfied", res.Requirements.Requirements)
	}
	for _, w := range res.Warnings {
		if strings.Contains(w, "deferred") {
			t.Fatalf("unexpected deferred preview warning: %q", w)
		}
	}
	assertPreviewNoWrites(t, e, "custom", "1.0.0")
}

// TestInstallDryRunPreviewTemplateLessBundledPrecondition guards uncached
// remote catalog bundles without a config template: the verified bundle is
// downloaded into a temporary directory that previewCatalogBundle removes, so
// bundled requirement preflight must stage from a retained extraction first.
func TestInstallDryRunPreviewTemplateLessBundledPrecondition(t *testing.T) {
	e := newTestEnv(t)
	rt := &ManifestRuntime{Requirements: []Requirement{
		{ID: "native_lib", Kind: "library", ProvidedBy: []string{"bundled"}, BundledPath: "lib/libFixture.so.5"},
		{ID: "voices", Kind: "data_dir", ConfigKey: "data_path", ProvidedBy: []string{"system", "user", "catalog"}},
	}}
	bundle, _ := e.bundle(bundleSpec{
		Engine: "custom", Version: "1.0.0", Sign: true, NoTemplate: true,
		Schema: genericSchema(), Assets: genericAssetsManifest(), Runtime: rt,
		Extras: map[string]tarFixtureFile{
			"lib/libFixture.so.5": {Data: []byte("bundled library"), Mode: 0o644},
		},
	})
	archive := filepath.Join(e.parent, "assets", "voices-1.0.0.tar.gz")
	writeTarGzFixture(t, archive, []tarFixtureFile{
		{Name: "model.bin", Data: []byte("model-1"), Mode: 0o644},
	})
	assetBase := serveFixtureAssets(t, filepath.Join(e.parent, "assets"))
	desc := genericAssetDescriptor(t, "voices", "1.0.0", archive, assetBase+"/"+filepath.Base(archive), func(d *CatalogAssetDescriptor) {
		d.Recommended = true
	})
	bundleBase := serveFixtureAssets(t, filepath.Dir(bundle))
	cat := buildCatalogFixture(t, catalogPluginSpec{
		Key: "custom", PublisherKey: e.pubB64, SourceRepo: "https://example.test/repo",
		Versions: map[string]string{"1.0.0": bundle},
		Assets:   []CatalogAssetDescriptor{desc},
		Mutate: func(p *CatalogPlugin) {
			v := p.Versions["1.0.0"]
			v.Assets[0].URL = bundleBase + "/" + filepath.Base(bundle)
			p.Versions["1.0.0"] = v
		},
	})
	idx, _, _ := e.catalog(cat, true)
	mgr := catalogMgr(e, idx, func(o *Options) { o.Host = genericTestHost() })
	res, err := mgr.Install(t.Context(), InstallRequest{
		Name: "custom", Version: "1.0.0", Recommended: true, DryRun: true, Yes: true,
	})
	requireNoError(t, err, "fresh catalog dry-run with template-less remote bundle")
	if !res.DryRun || res.Plan == nil || res.Changed {
		t.Fatalf("dry-run result = %+v", res)
	}
	if len(res.Plan.Assets) != 1 {
		t.Fatalf("plan assets = %+v, want one", res.Plan.Assets)
	}
	asset := res.Plan.Assets[0]
	if asset.ID != "voices" || asset.Action != "install" || asset.Installed {
		t.Fatalf("plan asset = %+v", asset)
	}
	var bundledOK bool
	for _, req := range res.Requirements.Requirements {
		if req.ID == "native_lib" && req.Satisfied && req.Detail == "bundled" {
			bundledOK = true
		}
	}
	if !bundledOK {
		t.Fatalf("requirements = %+v, want bundled native_lib satisfied", res.Requirements.Requirements)
	}
	for _, w := range res.Warnings {
		if strings.Contains(w, "deferred") {
			t.Fatalf("unexpected deferred preview warning: %q", w)
		}
	}
	assertPreviewNoWrites(t, e, "custom", "1.0.0")
}
