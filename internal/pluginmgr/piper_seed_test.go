package pluginmgr

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	enginehost "voicego/internal/plugin"
)

func piperModelRequirement() Requirement {
	return Requirement{
		ID: "piper_models", Kind: "model_dir", ConfigKey: "models_path",
		Default:    "~/.local/share/voicego/models",
		ProvidedBy: []string{"catalog", "user"},
	}
}

func piperModelManifest(req Requirement) *Manifest {
	return &Manifest{
		RuntimeConfig: &enginehost.PluginConfigSchema{
			Schema: 1,
			Fields: []enginehost.PluginConfigField{{Key: "voice", Type: "string"}, {Key: "models_path", Type: "string"}},
		},
		Runtime: &ManifestRuntime{Requirements: []Requirement{req}},
		Assets: &ManifestAssets{
			ContractVersion: AssetContractVersion,
			Kinds: map[string]ManifestAssetKind{
				"model": {
					Class:   AssetClassData,
					Display: ManifestAssetDisplay{Singular: "model", Plural: "models"},
					Binding: ManifestAssetBinding{
						Requirement: req.ID, RuntimeKey: "models_path",
						Root: BindingRootReqs, PathPolicy: PathPolicyComp,
					},
					Layout: ManifestAssetLayout{Validator: "generic_tree"},
				},
			},
		},
	}
}

func newPiperSeedWorld(t *testing.T, template string) (*testEnv, *Manager) {
	t.Helper()
	e := newTestEnv(t)
	manifest := piperModelManifest(piperModelRequirement())
	bundle, _ := e.bundle(bundleSpec{
		Engine: "custom", Version: "1.0.0", Sign: true,
		Template: template, Schema: manifest.RuntimeConfig, Assets: manifest.Assets, Runtime: manifest.Runtime,
	})
	dir := filepath.Join(e.parent, "assets")
	requireNoError(t, os.MkdirAll(dir, 0o700), "mkdir assets")
	index, _ := genericCatalogWithAssets(t, e, bundle, dir, []genericAssetSpec{{
		id: "piper-model", version: "1.0.0", content: "model-v1",
		mutate: func(d *CatalogAssetDescriptor) {
			d.Kind = "model"
			d.InstallPath = "vits-piper-ru"
			d.Recommended = true
		},
	}})
	mgr := catalogMgr(e, index, func(o *Options) { o.Host = genericTestHost() })
	return e, mgr
}

func TestFreshPiperRecommendedPreservesEmptyModelsPath(t *testing.T) {
	e, mgr := newPiperSeedWorld(t, "voice = \"en\"\nmodels_path = \"\"\n")
	res, err := mgr.Install(t.Context(), InstallRequest{
		Name: "custom", Version: "1.0.0", Recommended: true, Yes: true,
	})
	requireNoError(t, err, "fresh piper recommended install")
	if len(res.Assets) != 1 || res.Assets[0].Action != "install" || !res.Assets[0].Installed {
		t.Fatalf("assets = %+v", res.Assets)
	}
	cfgPath := e.paths.EngineConfigPath("custom")
	cfg, err := os.ReadFile(cfgPath)
	requireNoError(t, err, "read piper config")
	if got := decodeConfigMap(cfg)["models_path"]; got != "" {
		t.Fatalf("models_path = %v, want empty template value preserved (config %s)", got, cfg)
	}
	if strings.Contains(string(cfg), "~") {
		t.Fatalf("config persisted unexpanded tilde: %s", cfg)
	}
	// The model still installs under the expanded requirement default, which
	// mirrors piper's own models_path probe of ~/.local/share/voicego/models.
	root := filepath.Join(os.Getenv("HOME"), ".local", "share", "voicego", "models")
	if !pathExists(filepath.Join(root, "vits-piper-ru", "model.bin")) {
		t.Fatalf("model asset missing under expanded requirement default %s", root)
	}
	skipped := map[string]AssetSeedView{}
	for _, s := range res.AssetSkipped {
		skipped[s.RuntimeKey] = s
	}
	if s, ok := skipped["models_path"]; !ok || s.Reason != "key_present" {
		t.Fatalf("models_path skipped seed = %+v (all=%+v)", s, skipped)
	}
	ledger, err := LoadAssetLedger(e.paths, "custom")
	requireNoError(t, err, "load asset ledger")
	entry := ledger.Assets["piper-model"]
	if entry == nil {
		t.Fatal("ledger missing piper model asset")
	}
	for _, s := range entry.Seeded {
		if s.RuntimeKey == "models_path" {
			t.Fatalf("models_path unexpectedly seeded: %+v", entry.Seeded)
		}
	}
}

func TestFreshPiperAbsentModelsPathSeedsExpandedDefault(t *testing.T) {
	e, mgr := newPiperSeedWorld(t, "voice = \"en\"\n")
	_, err := mgr.Install(t.Context(), InstallRequest{
		Name: "custom", Version: "1.0.0", Recommended: true, Yes: true,
	})
	requireNoError(t, err, "fresh piper recommended install without models_path")
	cfg, err := os.ReadFile(e.paths.EngineConfigPath("custom"))
	requireNoError(t, err, "read piper config")
	want := filepath.Join(os.Getenv("HOME"), ".local", "share", "voicego", "models")
	if got := decodeConfigMap(cfg)["models_path"]; got != want {
		t.Fatalf("models_path = %v, want expanded default %s (config %s)", got, want, cfg)
	}
	if strings.Contains(string(cfg), "~") {
		t.Fatalf("config persisted unexpanded tilde: %s", cfg)
	}
}

func TestPiperModelBindingSeedSkipsUnresolvedHomePath(t *testing.T) {
	req := piperModelRequirement()
	manifest := piperModelManifest(req)
	env := &assetEnv{
		m: &Manager{Getenv: func(string) string { return "" }}, engine: "piper",
		manifest: manifest, cfgDoc: map[string]any{},
	}
	evals := env.evaluateSeeds(CatalogAssetDescriptor{ID: "piper-model", Kind: "model"}, manifest.Assets.Kinds["model"], map[string]any{}, true)
	if len(evals) != 1 {
		t.Fatalf("seed evals = %+v, want one binding seed", evals)
	}
	ev := evals[0]
	if !ev.skipped || ev.reason != "path_unresolved" {
		t.Fatalf("binding seed = %+v, want skipped path_unresolved", ev)
	}
}
