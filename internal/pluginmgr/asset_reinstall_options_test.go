package pluginmgr

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	enginehost "voicego/internal/plugin"
)

func reinstallFixtureTarFiles(files map[string]string) []tarFixtureFile {
	out := make([]tarFixtureFile, 0, len(files))
	for name, body := range files {
		out = append(out, tarFixtureFile{Name: name, Data: []byte(body)})
	}
	return out
}

func reinstallRHVoiceManifestAssets() *ManifestAssets {
	additional := false
	binding := ManifestAssetBinding{
		Requirement: "rhvoice_data", RuntimeKey: "data_path",
		Root: BindingRootData, PathPolicy: PathPolicyRelative,
	}
	display := func(singular, plural string) ManifestAssetDisplay {
		return ManifestAssetDisplay{Singular: singular, Plural: plural}
	}
	return &ManifestAssets{
		ContractVersion: AssetContractVersion,
		Kinds: map[string]ManifestAssetKind{
			"language": {
				Class:   AssetClassData,
				Display: display("language data", "language data"),
				Binding: binding,
				Layout: ManifestAssetLayout{
					Validator: "rhvoice_data",
					Required: []string{
						"language.info", "phonemes.xml", "labelling.xml",
						"phrasing.dt", "pitch-mod.dt", "*.fst",
					},
					Forbidden: []string{"voice.info", "voice.params", "16000/", "24000/"},
				},
			},
			"voice": {
				Class:   AssetClassData,
				Display: display("voice", "voices"),
				Binding: binding,
				Layout: ManifestAssetLayout{
					Validator: "rhvoice_data",
					Required:  []string{"voice.info", "voice.params"},
					Forbidden: []string{"language.info", "phonemes.xml", "*.fst"},
				},
				InstallOptions: &ManifestInstallOptions{
					Type:                 AssetOptionObject,
					AdditionalProperties: &additional,
					Properties: map[string]ManifestOptionProperty{
						"initial_default": {Type: "bool", Default: json.RawMessage(`true`)},
					},
				},
				Seeds: []ManifestAssetSeed{
					{RuntimeKey: "default_voice", ValueFrom: "asset.voice", OnlyIfOption: "initial_default"},
					{RuntimeKey: "default_language", ValueFrom: "asset.language", OnlyIfOption: "initial_default"},
				},
			},
		},
	}
}

func TestPhase2NonPurgeRemoveReinstallRecommendedAssetsOverlay(t *testing.T) {
	e := newTestEnv(t)
	const engine = "rhvoice"
	ctx := t.Context()

	runtime := &ManifestRuntime{Requirements: []Requirement{{
		ID: "rhvoice_data", Kind: "voice_data", ConfigKey: "data_path",
		ProvidedBy: []string{"system", "user", "catalog"},
	}}}
	schema := &enginehost.PluginConfigSchema{
		Schema: 1,
		Fields: []enginehost.PluginConfigField{
			{Key: "data_path", Type: "string"},
			{Key: "default_voice", Type: "string"},
			{Key: "default_language", Type: "string"},
		},
	}
	const templateText = "# template: catalog seeds data_path, default_voice, default_language\n"
	bundlePath, manifest := e.bundle(bundleSpec{
		Engine: engine, Version: "1.0.0", Sign: true,
		Binary:   readFakeEngineBytes(t),
		Template: templateText,
		Schema:   schema, Runtime: runtime, Assets: reinstallRHVoiceManifestAssets(),
	})

	assetDir := filepath.Join(e.parent, "rh-assets")
	langArchive := filepath.Join(assetDir, "rhvoice-lang-ru-1.0.0.tar.gz")
	voiceArchive := filepath.Join(assetDir, "rhvoice-voice-irina-1.0.0.tar.gz")
	writeTarGzFixture(t, langArchive, reinstallFixtureTarFiles(rhvoiceLanguageFiles("Russian")))
	writeTarGzFixture(t, voiceArchive, reinstallFixtureTarFiles(rhvoiceVoiceFiles("Irina", "Russian")))
	assetBase := serveFixtureAssets(t, assetDir)

	langDesc := genericAssetDescriptor(t, "rhvoice-lang-ru", "1.0.0", langArchive, assetBase+"/"+filepath.Base(langArchive),
		func(d *CatalogAssetDescriptor) {
			d.Kind = "language"
			d.InstallPath = "languages/Russian"
			d.Language = "ru"
			d.Recommended = true
			d.DisplayName = "RHVoice Russian language data"
		})
	voiceDesc := genericAssetDescriptor(t, "rhvoice-voice-irina", "1.0.0", voiceArchive, assetBase+"/"+filepath.Base(voiceArchive),
		func(d *CatalogAssetDescriptor) {
			d.Kind = "voice"
			d.InstallPath = "voices/irina"
			d.Language = "ru"
			d.Voice = "Irina"
			d.Requires = []string{"rhvoice-lang-ru"}
			d.Recommended = true
			d.DisplayName = "RHVoice Russian voice: Irina"
		})
	cat := buildCatalogFixture(t, catalogPluginSpec{
		Key: engine, PublisherKey: e.pubB64, SourceRepo: "https://example.test/repo",
		Versions: map[string]string{"1.0.0": bundlePath},
		Assets:   []CatalogAssetDescriptor{langDesc, voiceDesc},
	})
	index, _, _ := e.catalog(cat, true)

	mgrOptions := func(tr *phase2CountingTransport) []func(*Options) {
		return []func(*Options){func(o *Options) {
			o.Host = genericTestHost()
			o.NoCheck = false
			o.ConformanceTimeout = 30 * time.Second
			o.HTTPClient = &http.Client{Transport: tr}
		}}
	}
	tr := &phase2CountingTransport{}
	mgr := catalogMgr(e, index, mgrOptions(tr)...)
	fresh, err := mgr.Install(ctx, InstallRequest{Name: engine, Version: "1.0.0", Yes: true})
	requireNoError(t, err, "fresh install with recommended assets")
	if len(fresh.Assets) != 2 {
		t.Fatalf("fresh install assets = %+v, want 2 recommended assets", fresh.Assets)
	}
	for _, a := range fresh.Assets {
		if a.Action != "install" || !a.Installed {
			t.Fatalf("fresh asset action = %+v, want install", a)
		}
	}
	finalRoot := e.paths.EngineDataDir(engine)
	cfgPath := e.paths.EngineConfigPath(engine)
	cfgBefore, err := os.ReadFile(cfgPath)
	requireNoError(t, err, "read seeded config")
	cfgDoc := decodeConfigMap(cfgBefore)
	if cfgDoc["data_path"] != finalRoot || cfgDoc["default_voice"] != "Irina" || cfgDoc["default_language"] != "ru" {
		t.Fatalf("seeded config = %+v", cfgDoc)
	}
	for _, rel := range []string{"languages/Russian/language.info", "voices/irina/voice.info"} {
		if !pathExists(filepath.Join(finalRoot, filepath.FromSlash(rel))) {
			t.Fatalf("fresh install missing %s under %s", rel, finalRoot)
		}
	}
	ledger, err := LoadAssetLedger(e.paths, engine)
	requireNoError(t, err, "load fresh asset ledger")
	if ledger.Assets["rhvoice-lang-ru"] == nil || ledger.Assets["rhvoice-voice-irina"] == nil {
		t.Fatalf("fresh asset ledger = %+v", ledger)
	}
	// The language kind has no install_options, so JSON reload yields nil while
	// resolution for the same kind returns an empty map.
	if opts := ledger.Assets["rhvoice-lang-ru"].InstallOptions; opts != nil {
		t.Fatalf("language install_options after reload = %#v, want nil", opts)
	}

	if _, err := mgr.Remove(ctx, RemoveRequest{Name: engine}); err != nil {
		t.Fatalf("non-purge remove: %v", err)
	}
	if !pathExists(filepath.Join(finalRoot, "languages/Russian/language.info")) ||
		!pathExists(filepath.Join(finalRoot, "voices/irina/voice.info")) {
		t.Fatalf("non-purge remove deleted installed asset trees under %s", finalRoot)
	}
	cfgAfterRemove, err := os.ReadFile(cfgPath)
	requireNoError(t, err, "config kept after non-purge remove")
	if string(cfgAfterRemove) != string(cfgBefore) {
		t.Fatalf("non-purge remove changed config:\nbefore=%q\nafter=%q", cfgBefore, cfgAfterRemove)
	}

	tr2 := &phase2CountingTransport{}
	mgr2 := catalogMgr(e, index, mgrOptions(tr2)...)
	stage, err := prepareFreshInstallAssets(ctx, mgr2, engine, manifest, "1.0.0",
		[]byte(templateText), cfgAfterRemove,
		AssetInstallRequest{Engine: engine, RecommendedOnly: true})
	requireNoError(t, err, "prepare fresh reinstall asset stage")
	overlay := decodeConfigMap(stage.OverlayConfig)
	overlayRoot, _ := overlay["data_path"].(string)
	if overlayRoot == "" {
		stage.Cleanup()
		t.Fatalf("reinstall overlay has no data_path: %+v", overlay)
	}
	if !pathExists(filepath.Join(overlayRoot, "languages/Russian/language.info")) ||
		!pathExists(filepath.Join(overlayRoot, "voices/irina/voice.info")) {
		stage.Cleanup()
		t.Fatalf("reinstall overlay data_path %s lacks installed language/voice trees", overlayRoot)
	}
	if overlay["default_voice"] != "Irina" || overlay["default_language"] != "ru" {
		stage.Cleanup()
		t.Fatalf("reinstall overlay lost seed values: %+v", overlay)
	}
	stage.Cleanup()

	reinstalled, err := mgr2.Install(ctx, InstallRequest{Name: engine, Version: "1.0.0", Yes: true})
	requireNoError(t, err, "reinstall after non-purge remove")
	if len(reinstalled.Assets) != 2 {
		t.Fatalf("reinstall assets = %+v, want 2", reinstalled.Assets)
	}
	for _, a := range reinstalled.Assets {
		if a.Action != "none" {
			t.Fatalf("reinstall asset action = %+v, want none (unchanged)", a)
		}
	}
	if got := tr2.count("/" + filepath.Base(langArchive)); got != 0 {
		t.Fatalf("reinstall refetched language archive %d times, want 0", got)
	}
	if got := tr2.count("/" + filepath.Base(voiceArchive)); got != 0 {
		t.Fatalf("reinstall refetched voice archive %d times, want 0", got)
	}
	if _, err := VerifyAssets(ctx, mgr2, AssetVerifyRequest{Engine: engine}); err != nil {
		t.Fatalf("verify reinstalled assets: %v", err)
	}
}
