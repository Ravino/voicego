package pluginmgr

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"voicego/internal/configedit"
	"voicego/internal/hostcompat"
	enginehost "voicego/internal/plugin"
)

func genericTestHost() *hostcompat.HostProfile {
	return &hostcompat.HostProfile{
		OS: "linux", Arch: "amd64", LibcType: "glibc", LibcVersion: "2.36",
		GLIBCXXMax: "3.4.30", Kernel: "6.6.12",
	}
}

func genericSchema() *enginehost.PluginConfigSchema {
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

func genericRuntime() *ManifestRuntime {
	return &ManifestRuntime{Requirements: []Requirement{{
		ID: "voices", Kind: "data_dir", ConfigKey: "data_path",
		ProvidedBy: []string{"system", "user", "catalog"},
	}}}
}

func genericAssetsManifest() *ManifestAssets {
	f := false
	return &ManifestAssets{
		ContractVersion: AssetContractVersion,
		Kinds: map[string]ManifestAssetKind{
			"voices": {
				Class:   AssetClassData,
				Display: ManifestAssetDisplay{Singular: "voice", Plural: "voices"},
				Binding: ManifestAssetBinding{
					Requirement: "voices", RuntimeKey: "data_path",
					Root: BindingRootData, PathPolicy: PathPolicyComp,
				},
				Layout: ManifestAssetLayout{Validator: "generic_tree"},
				InstallOptions: &ManifestInstallOptions{
					Type:                 AssetOptionObject,
					AdditionalProperties: &f,
					Properties: map[string]ManifestOptionProperty{
						"model_tag": {
							Type: "string", Enum: json.RawMessage(`["small","large"]`),
							Default: json.RawMessage(`"small"`),
						},
						"enable": {
							Type: "bool", Default: json.RawMessage(`false`),
						},
					},
				},
				Seeds: []ManifestAssetSeed{
					{RuntimeKey: "custom_model", ValueFrom: "install_option.model_tag"},
					{RuntimeKey: "custom_enabled", ValueFrom: "install_option.enable", OnlyIfOption: "enable"},
				},
			},
		},
	}
}

func serveFixtureAssets(t *testing.T, dir string) string {
	t.Helper()
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	t.Cleanup(srv.Close)
	return srv.URL
}

func genericAssetDescriptor(t *testing.T, id, version, archivePath, archiveURL string, mutate func(*CatalogAssetDescriptor)) CatalogAssetDescriptor {
	t.Helper()
	data, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatalf("read asset archive: %v", err)
	}
	if archiveURL == "" {
		archiveURL = "http://127.0.0.1:1/unused.tar.gz"
	}
	art := CatalogArtifact{
		Variant: "data", OS: "any", Arch: "any",
		URL: archiveURL, SHA256: sha256HexBytes(data),
		Size: int64(len(data)), Format: "tar.gz",
		HostRequirements: hostcompat.HostRequirements{OS: "any", Arch: "any"},
	}
	desc := CatalogAssetDescriptor{
		ID: id, Kind: "voices", AssetVersion: version,
		RequiresPlugin: ">=1.0.0 <2.0.0", MinVoicego: "2.7.0",
		DisplayName: "Generic voice " + id, Description: "Generic asset fixture",
		License: "CC-BY-4.0", LicenseURL: "https://example.test/license",
		LicenseClass: "nonfree", SourceURL: "https://example.test/source",
		SourceRevision: "deadbeef", BuildRecipe: "scripts/build_recipe.py",
		InstallPath: id, Artifacts: []CatalogArtifact{art},
	}
	if mutate != nil {
		mutate(&desc)
	}
	return desc
}

type genericAssetWorld struct {
	e       *testEnv
	index   string
	bundle  string
	archive string
}

func newGenericAssetWorld(t *testing.T, pluginVersion, assetID, assetVersion string, mutateDesc func(*CatalogAssetDescriptor)) *genericAssetWorld {
	t.Helper()
	e := newTestEnv(t)
	bundle, _ := e.bundle(bundleSpec{
		Engine: "custom", Version: pluginVersion, Sign: true,
		Template: "voice = \"en\"\n", Schema: genericSchema(), Assets: genericAssetsManifest(), Runtime: genericRuntime(),
	})
	archive := filepath.Join(e.parent, "assets", assetID+"-"+assetVersion+".tar.gz")
	writeTarGzFixture(t, archive, []tarFixtureFile{
		{Name: "model.bin", Data: []byte("model-" + assetVersion), Mode: 0o644},
		{Name: "meta.json", Data: []byte(`{"version":"` + assetVersion + `"}`), Mode: 0o644},
	})
	base := serveFixtureAssets(t, filepath.Join(e.parent, "assets"))
	desc := genericAssetDescriptor(t, assetID, assetVersion, archive, base+"/"+filepath.Base(archive), mutateDesc)
	cat := buildCatalogFixture(t, catalogPluginSpec{
		Key: "custom", PublisherKey: e.pubB64, SourceRepo: "https://example.test/repo",
		Versions: map[string]string{pluginVersion: bundle},
		Assets:   []CatalogAssetDescriptor{desc},
	})
	index, _, _ := e.catalog(cat, true)
	return &genericAssetWorld{e: e, index: index, bundle: bundle, archive: archive}
}

func (w *genericAssetWorld) manager(adjust ...func(*Options)) *Manager {
	return catalogMgr(w.e, w.index, append([]func(*Options){func(o *Options) { o.Host = genericTestHost() }}, adjust...)...)
}

func TestSchema2ManifestValidationRules(t *testing.T) {
	valid := func() *Manifest {
		return &Manifest{
			SchemaVersion: ManifestSchemaVersion, Engine: "custom", PluginVersion: "1.0.0",
			RuntimeConfig: genericSchema(), Runtime: genericRuntime(), Assets: genericAssetsManifest(),
		}
	}
	cases := []struct {
		name    string
		mutate  func(*Manifest)
		wantSub string
	}{
		{"library class rejected", func(m *Manifest) {
			k := m.Assets.Kinds["voices"]
			k.Class = AssetClassLibrary
			m.Assets.Kinds["voices"] = k
		}, "class library is reserved"},
		{"undeclared binding key", func(m *Manifest) {
			k := m.Assets.Kinds["voices"]
			k.Binding.RuntimeKey = "nope"
			m.Assets.Kinds["voices"] = k
		}, "not declared in runtime_config"},
		{"forbidden option secret", func(m *Manifest) {
			k := m.Assets.Kinds["voices"]
			k.InstallOptions.Properties["secret"] = ManifestOptionProperty{Type: "string"}
			m.Assets.Kinds["voices"] = k
		}, "forbidden"},
		{"option shadows runtime key", func(m *Manifest) {
			k := m.Assets.Kinds["voices"]
			k.InstallOptions.Properties["custom_model"] = ManifestOptionProperty{Type: "string"}
			m.Assets.Kinds["voices"] = k
		}, "shadow runtime_config key"},
		{"additionalProperties true", func(m *Manifest) {
			k := m.Assets.Kinds["voices"]
			tr := true
			k.InstallOptions.AdditionalProperties = &tr
			m.Assets.Kinds["voices"] = k
		}, "additionalProperties must be false"},
		{"seed unknown runtime key", func(m *Manifest) {
			k := m.Assets.Kinds["voices"]
			k.Seeds[0].RuntimeKey = "ghost"
			m.Assets.Kinds["voices"] = k
		}, "not declared in runtime_config"},
		{"seed unknown option", func(m *Manifest) {
			k := m.Assets.Kinds["voices"]
			k.Seeds[0].ValueFrom = "install_option.ghost"
			m.Assets.Kinds["voices"] = k
		}, "unknown install option"},
		{"seed bad value_from", func(m *Manifest) {
			k := m.Assets.Kinds["voices"]
			k.Seeds[0].ValueFrom = "runtime.secret"
			m.Assets.Kinds["voices"] = k
		}, "value_from"},
		{"schema2 without runtime_config", func(m *Manifest) { m.RuntimeConfig = nil }, "requires runtime_config"},
		{"schema2 without assets", func(m *Manifest) { m.Assets = nil }, "requires assets"},
		{"schema2 with config_schema", func(m *Manifest) { m.ConfigSchema = genericSchema() }, "must use runtime_config"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := valid()
			tc.mutate(m)
			err := validateManifestTestManifest(m)
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error = %v, want substring %q", err, tc.wantSub)
			}
		})
	}
	if err := validateManifestTestManifest(valid()); err != nil {
		t.Fatalf("valid manifest rejected: %v", err)
	}
	// Unknown schema-2 manifest keys and trailing JSON are rejected strictly.
	raw := `{"schema_version":2,"engine":"custom","plugin_version":"1.0.0","runtime_config":{"schema":1},"assets":{"contract_version":1,"kinds":{}},"extra":1}`
	if _, err := ParseManifest([]byte(raw)); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("unknown field error = %v", err)
	}
	if _, err := ParseManifest([]byte(raw + `{}`)); err == nil {
		t.Fatal("trailing manifest data accepted")
	}
	// Schema 1 remains asset-less: assets must be rejected.
	v1 := valid()
	v1.SchemaVersion = ManifestSchemaVersionV1
	v1.RuntimeConfig = nil
	v1.Runtime = nil
	if err := validateManifestTestManifest(v1); err == nil || !strings.Contains(err.Error(), "cannot declare runtime_config or assets") {
		t.Fatalf("schema1 assets error = %v", err)
	}
}

func validateManifestTestManifest(m *Manifest) error {
	// ValidateManifest requires files and compatibility; add minimal valid tables.
	if len(m.Files) == 0 {
		m.Files = map[string]ManifestFile{
			EngineBinaryName(m.Engine): {SHA256: strings.Repeat("a", 64), Size: 1, Mode: "0755"},
			m.Engine + "-LICENSE.txt":  {SHA256: strings.Repeat("b", 64), Size: 1, Mode: "0644"},
		}
	}
	if m.Source == nil {
		m.Source = &ManifestSource{URL: "https://example.test/plugin"}
	}
	if m.Compatibility == nil {
		m.Compatibility = &ManifestCompatibility{
			EngineProtocol: &EngineProtocolRange{Major: ManifestHostMajor, MinMinor: 0},
			MinVoicego:     "2.7.0",
		}
	}
	return ValidateManifest(m, "2.7.0")
}

func TestAssetGenericInstallSeedsAndOwnership(t *testing.T) {
	w := newGenericAssetWorld(t, "1.0.0", "voice-small", "1.0.0", nil)
	e := w.e
	mgr := w.manager()
	ctx := t.Context()
	if _, err := mgr.Install(ctx, InstallRequest{Name: "custom", Version: "1.0.0", NoAssets: true}); err != nil {
		t.Fatalf("install engine: %v", err)
	}
	cfgPath := e.paths.EngineConfigPath("custom")
	// Simulate absence of runtime config before asset install so seeds create it
	// from the installed template.
	if err := os.Remove(cfgPath); err != nil && !os.IsNotExist(err) {
		t.Fatalf("remove config: %v", err)
	}

	list, err := ListAssets(ctx, mgr, AssetListRequest{Engine: "custom"})
	if err != nil {
		t.Fatalf("list assets: %v", err)
	}
	if len(list.Assets) != 1 || list.Assets[0].ID != "voice-small" || list.Assets[0].LicenseClass != "nonfree" {
		t.Fatalf("list = %+v", list.Assets)
	}
	if list.Host.OS != "linux" || list.Assets[0].InstallOptions["model_tag"] != "small" {
		t.Fatalf("list host/options = %+v", list.Assets[0])
	}

	// Dry-run writes nothing and seeds are reported as planned.
	dry, err := InstallAssets(ctx, mgr, AssetInstallRequest{
		Engine: "custom", Assets: []string{"voice-small"},
		InstallOptions: map[string]string{"model_tag": "large", "enable": "true"}, DryRun: true,
	})
	if err != nil {
		t.Fatalf("dry-run install asset: %v", err)
	}
	if !dry.DryRun || dry.Changed {
		t.Fatalf("dry-run result = %+v", dry)
	}
	if pathExists(cfgPath) {
		t.Fatal("dry-run created runtime config")
	}
	if len(dry.Assets) != 1 || dry.Assets[0].Action != "install" {
		t.Fatalf("dry-run assets = %+v", dry.Assets)
	}

	res, err := InstallAssets(ctx, mgr, AssetInstallRequest{
		Engine: "custom", Assets: []string{"voice-small"},
		InstallOptions: map[string]string{"model_tag": "large", "enable": "true"},
	})
	requireNoError(t, err, "install asset")
	if !res.Changed || len(res.Assets) != 1 || res.Assets[0].Installed != true || res.Assets[0].Action != "install" {
		t.Fatalf("install result = %+v", res)
	}
	cfgData, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read seeded config: %v", err)
	}
	cfgText := string(cfgData)
	if !strings.Contains(cfgText, `custom_model = "large"`) || !strings.Contains(cfgText, "custom_enabled = true") {
		t.Fatalf("seeded config = %q", cfgText)
	}
	ledger, err := LoadAssetLedger(e.paths, "custom")
	if err != nil || ledger == nil || ledger.Assets["voice-small"] == nil {
		t.Fatalf("asset ledger = %+v, %v", ledger, err)
	}
	seeded := ledger.Assets["voice-small"].Seeded
	if len(seeded) != 3 {
		t.Fatalf("ledger seeded = %+v", seeded)
	}
	if seeded[2].RuntimeKey != "data_path" || seeded[2].Value != filepath.Join(e.paths.EngineDataDir("custom")) {
		t.Fatalf("binding seed = %+v", seeded[2])
	}
	// The installed tree exists under engine data, with marker and ledger path.
	entry := ledger.Assets["voice-small"]
	if !strings.HasPrefix(entry.Path, e.paths.EngineDataDir("custom")) || !pathExists(filepath.Join(entry.Path, "model.bin")) {
		t.Fatalf("installed path = %q", entry.Path)
	}

	// Verify reports OK, then a changed option reinstall leaves runtime config
	// byte-identical and does not re-run seeds.
	ver, err := VerifyAssets(ctx, mgr, AssetVerifyRequest{Engine: "custom"})
	requireNoError(t, err, "verify assets")
	if !ver.OK || len(ver.Assets) != 1 || !ver.Assets[0].OK {
		t.Fatalf("verify = %+v", ver)
	}
	before := append([]byte(nil), cfgData...)
	reinstall, err := InstallAssets(ctx, mgr, AssetInstallRequest{
		Engine: "custom", Assets: []string{"voice-small"},
		InstallOptions: map[string]string{"model_tag": "small", "enable": "true"},
		Force:          true,
	})
	requireNoError(t, err, "reinstall asset with changed option")
	if reinstall.Assets[0].Action != "reinstall" {
		t.Fatalf("reinstall action = %+v", reinstall.Assets[0])
	}
	after, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config after reinstall: %v", err)
	}
	if string(after) != string(before) {
		t.Fatalf("runtime config changed on reinstall:\nbefore=%q\nafter=%q", before, after)
	}
	ledger, _ = LoadAssetLedger(e.paths, "custom")
	if got := ledger.Assets["voice-small"].InstallOptions["model_tag"]; got != "small" {
		t.Fatalf("install option not updated: %v", got)
	}
	reinstalledSeeded := ledger.Assets["voice-small"].Seeded
	if len(reinstalledSeeded) != 3 || reinstalledSeeded[0].RuntimeKey != "custom_model" || reinstalledSeeded[0].Value != "large" ||
		reinstalledSeeded[1].RuntimeKey != "custom_enabled" || reinstalledSeeded[1].Value != true ||
		reinstalledSeeded[2].RuntimeKey != "data_path" || reinstalledSeeded[2].Value != filepath.Join(e.paths.EngineDataDir("custom")) {
		t.Fatalf("reinstall must preserve original seed provenance without reapplying, ledger seeded = %+v", reinstalledSeeded)
	}
}

func TestAssetGenericExistingConfigIsByteIdentical(t *testing.T) {
	w := newGenericAssetWorld(t, "1.0.0", "voice-small", "1.0.0", nil)
	e := w.e
	mgr := w.manager()
	ctx := t.Context()
	if _, err := mgr.Install(ctx, InstallRequest{Name: "custom", Version: "1.0.0", NoAssets: true}); err != nil {
		t.Fatalf("install engine: %v", err)
	}
	cfgPath := e.paths.EngineConfigPath("custom")
	userConfig := []byte("# user-owned runtime config\nvoice = \"en\"\ncustom_model = \"user-choice\"\ndata_path = \"" + e.paths.EngineDataDir("custom") + "\"\n")
	writeTestFile(t, cfgPath, userConfig, 0o600)

	res, err := InstallAssets(ctx, mgr, AssetInstallRequest{
		Engine: "custom", Assets: []string{"voice-small"},
		InstallOptions: map[string]string{"model_tag": "large"},
	})
	requireNoError(t, err, "install asset over existing config")
	if len(res.Assets[0].SeedsSkipped) == 0 && len(res.SeedsSkipped) == 0 {
		t.Fatalf("expected skipped seed report, got %+v", res)
	}
	skippedByKey := map[string]AssetSeedView{}
	for _, seed := range append(append([]AssetSeedView{}, res.Assets[0].SeedsSkipped...), res.SeedsSkipped...) {
		skippedByKey[seed.RuntimeKey] = seed
	}
	for _, key := range []string{"custom_model", "data_path"} {
		if seed, ok := skippedByKey[key]; !ok || seed.Reason != "key_present" {
			t.Fatalf("existing config seed %s skipped = %+v, want reason key_present", key, seed)
		}
	}
	got, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if string(got) != string(userConfig) {
		t.Fatalf("existing runtime config modified: %q", got)
	}
	list, err := ListAssets(ctx, mgr, AssetListRequest{Engine: "custom", InstalledOnly: true})
	requireNoError(t, err, "list installed")
	if len(list.Assets) != 1 || !list.Assets[0].Installed || len(list.Assets[0].SeedsSkipped) == 0 {
		t.Fatalf("list installed = %+v", list.Assets)
	}
	if len(list.Assets[0].Seeds) != 0 {
		t.Fatalf("expected only skipped seed info: %+v", list.Assets[0])
	}
	// Update, verify, remove, and purge never touch the existing runtime config.
	_, err = UpdateAssets(ctx, mgr, AssetUpdateRequest{Engine: "custom", All: true, Yes: true})
	requireNoError(t, err, "update assets")
	_, err = VerifyAssets(ctx, mgr, AssetVerifyRequest{Engine: "custom"})
	requireNoError(t, err, "verify assets")
	_, err = RemoveAssets(ctx, mgr, AssetRemoveRequest{Engine: "custom", Assets: []string{"voice-small"}, Force: true})
	requireNoError(t, err, "force remove asset")
	got, err = os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config after remove: %v", err)
	}
	if string(got) != string(userConfig) {
		t.Fatalf("existing runtime config modified by asset lifecycle: %q", got)
	}
}

func TestAssetGenericHostSelectionLifecycle(t *testing.T) {
	e := newTestEnv(t)
	bundle, _ := e.bundle(bundleSpec{
		Engine: "custom", Version: "1.0.0", Sign: true,
		Template: "voice = \"en\"\n", Schema: genericSchema(), Assets: genericAssetsManifest(), Runtime: genericRuntime(),
	})
	archive := filepath.Join(e.parent, "assets", "voice-host.tar.gz")
	writeTarGzFixture(t, archive, []tarFixtureFile{{Name: "model.bin", Data: []byte("host-model"), Mode: 0o644}})
	data, _ := os.ReadFile(archive)
	sha, size := sha256HexBytes(data), int64(len(data))
	url := serveFixtureAssets(t, filepath.Dir(archive)) + "/" + filepath.Base(archive)
	cxxMax := "3.4.30"
	oldArt := CatalogArtifact{
		Variant: "linux-glibc-231", OS: "linux", Arch: "amd64", URL: url, SHA256: sha, Size: size, Format: "tar.gz",
		HostRequirements: hostcompat.HostRequirements{
			OS: "linux", Arch: "amd64",
			Libc:       &hostcompat.LibcRequirement{Type: "glibc", MinVersion: "2.31"},
			GLIBCXXMax: &cxxMax,
			KernelMin:  "5.10", BundledLibs: []string{},
		},
	}
	newArt := oldArt
	newArt.Variant = "linux-glibc-234"
	newArt.HostRequirements.Libc = &hostcompat.LibcRequirement{Type: "glibc", MinVersion: "2.34"}
	muslArt := oldArt
	muslArt.Variant = "linux-musl"
	muslArt.HostRequirements.Libc = &hostcompat.LibcRequirement{Type: "musl", MinVersion: "1.2"}
	muslArt.HostRequirements.GLIBCXXMax = nil
	desc := genericAssetDescriptor(t, "voice-host", "1.0.0", archive, url, func(d *CatalogAssetDescriptor) {
		d.Artifacts = []CatalogArtifact{newArt, muslArt, oldArt}
	})
	cat := buildCatalogFixture(t, catalogPluginSpec{
		Key: "custom", PublisherKey: e.pubB64, SourceRepo: "https://example.test/repo",
		Versions: map[string]string{"1.0.0": bundle}, Assets: []CatalogAssetDescriptor{desc},
	})
	index, _, _ := e.catalog(cat, true)
	mgr := catalogMgr(e, index, func(o *Options) { o.Host = genericTestHost() })
	ctx := t.Context()
	if _, err := mgr.Install(ctx, InstallRequest{Name: "custom", Version: "1.0.0", NoAssets: true}); err != nil {
		t.Fatalf("install engine: %v", err)
	}
	list, err := ListAssets(ctx, mgr, AssetListRequest{Engine: "custom"})
	requireNoError(t, err, "list asset")
	if len(list.Assets) != 1 {
		t.Fatalf("list = %+v", list.Assets)
	}
	v := list.Assets[0]
	if v.Chosen == nil || v.Chosen.Variant != "linux-glibc-231" {
		t.Fatalf("chosen = %+v", v.Chosen)
	}
	if len(v.Rejected) < 2 {
		t.Fatalf("rejected = %+v", v.Rejected)
	}
	res, err := InstallAssets(ctx, mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"voice-host"}})
	requireNoError(t, err, "install host-selected asset")
	if res.Assets[0].Chosen == nil || res.Assets[0].Chosen.Variant != "linux-glibc-231" {
		t.Fatalf("install chosen = %+v", res.Assets[0].Chosen)
	}
	ledger, _ := LoadAssetLedger(e.paths, "custom")
	if got := ledger.Assets["voice-host"].Artifact.Variant; got != "linux-glibc-231" {
		t.Fatalf("installed artifact variant = %q", got)
	}

	// Unknown libstdc++ version fails closed with exit-3 diagnostics including
	// host profile and unmet constraints.
	badHost := genericTestHost()
	badHost.GLIBCXXMax = ""
	badMgr := catalogMgr(e, index, func(o *Options) { o.Host = badHost })
	if _, err := RemoveAssets(ctx, mgr, AssetRemoveRequest{Engine: "custom", Assets: []string{"voice-host"}, Force: true}); err != nil {
		t.Fatalf("remove asset: %v", err)
	}
	if _, err := InstallAssets(ctx, badMgr, AssetInstallRequest{
		Engine: "custom", Assets: []string{"voice-host"}, Force: true,
	}); err == nil {
		t.Fatal("install succeeded with unknown glibcxx host version")
	} else if !IsCode(err, configedit.ExitValidation) || !strings.Contains(err.Error(), "host") {
		t.Fatalf("unknown host error = %v", err)
	}
}

func TestAssetCatalogV2FrozenV1Coexistence(t *testing.T) {
	e := newTestEnv(t)
	bundle, _ := e.bundle(bundleSpec{Engine: "alpha", Version: "1.0.0", Sign: true})
	cat := e.simpleCatalog("alpha", "1.0.0", bundle)
	index, data, sig := e.catalog(cat, true)
	if filepath.Base(index) != "plugin-index-v2.json" {
		t.Fatalf("index filename = %q", index)
	}
	if len(sig) == 0 || len(data) == 0 || !pathExists(index+".sig") {
		t.Fatal("v2 catalog/signature missing")
	}
	dir := filepath.Dir(index)
	v1Path := filepath.Join(dir, "plugin-index.json")
	v1Sig := filepath.Join(dir, "plugin-index.json.sig")
	v1Data := []byte(`{"schema_version":1,"frozen":true}`)
	v1SigData := []byte("frozen-v1-signature")
	writeTestFile(t, v1Path, v1Data, 0o644)
	writeTestFile(t, v1Sig, v1SigData, 0o644)

	res, err := LoadIndex(t.Context(), IndexOptions{
		URL: index, TrustKeyPath: e.trustKeyPath, CacheDir: t.TempDir(), Getenv: os.Getenv,
	})
	requireNoError(t, err, "load v2 catalog")
	if res.SignedKeyID != e.keyID || res.Catalog == nil || res.Catalog.SchemaVersion != CatalogSchemaVersion {
		t.Fatalf("loaded v2 catalog = %+v", res)
	}
	gotV1, _ := os.ReadFile(v1Path)
	gotV1Sig, _ := os.ReadFile(v1Sig)
	if string(gotV1) != string(v1Data) || string(gotV1Sig) != string(v1SigData) {
		t.Fatal("frozen v1 catalog files changed during v2 load")
	}
	// A v1 catalog passed directly as the source is rejected; no schema-1
	// catalog reader exists.
	_, err = LoadIndex(t.Context(), IndexOptions{
		URL: v1Path, TrustKeyPath: e.trustKeyPath, CacheDir: t.TempDir(), Getenv: os.Getenv,
	})
	assertExitCode(t, err, configedit.ExitValidation)
}

func TestPluginRemovePurgePreservesSchema2RuntimeConfig(t *testing.T) {
	t.Run("asset-bearing", func(t *testing.T) {
		w := newGenericAssetWorld(t, "1.0.0", "voice-small", "1.0.0", nil)
		e := w.e
		mgr := w.manager()
		ctx := t.Context()
		if _, err := mgr.Install(ctx, InstallRequest{Name: "custom", Version: "1.0.0", NoAssets: true}); err != nil {
			t.Fatalf("install engine: %v", err)
		}
		cfgPath := e.paths.EngineConfigPath("custom")
		userConfig := []byte("# user-owned runtime config\nvoice = \"en\"\ncustom_model = \"user-choice\"\ndata_path = \"" + e.paths.EngineDataDir("custom") + "\"\n")
		writeTestFile(t, cfgPath, userConfig, 0o600)
		if _, err := InstallAssets(ctx, mgr, AssetInstallRequest{
			Engine: "custom", Assets: []string{"voice-small"},
		}); err != nil {
			t.Fatalf("install asset: %v", err)
		}
		assetPath := filepath.Join(e.paths.EngineDataDir("custom"), "voice-small")

		preview, err := mgr.Remove(ctx, RemoveRequest{Name: "custom", Purge: true, Force: true, DryRun: true})
		requireNoError(t, err, "dry-run remove purge")
		if preview.Plan == nil || preview.Plan.RemoveConfig {
			t.Fatalf("dry-run purge plan = %+v", preview.Plan)
		}
		if !pathExists(cfgPath) || !pathExists(assetPath) {
			t.Fatal("dry-run changed state")
		}
		res, err := mgr.Remove(ctx, RemoveRequest{Name: "custom", Purge: true, Force: true})
		requireNoError(t, err, "remove purge")
		got, rerr := os.ReadFile(cfgPath)
		if rerr != nil {
			t.Fatalf("runtime config removed by purge: %v", rerr)
		}
		if string(got) != string(userConfig) {
			t.Fatalf("runtime config modified: %q", got)
		}
		if pathExists(assetPath) || pathExists(AssetLedgerPath(e.paths, "custom")) || pathExists(e.ledgerPath("custom")) {
			t.Fatal("purge left managed asset or plugin state")
		}
		found := false
		for _, warn := range res.Warnings {
			if strings.Contains(warn, "does not delete runtime config") {
				found = true
			}
		}
		if !found {
			t.Fatalf("purge warnings = %v", res.Warnings)
		}
	})
	t.Run("schema2 without assets", func(t *testing.T) {
		w := newGenericAssetWorld(t, "1.0.0", "voice-small", "1.0.0", nil)
		e := w.e
		mgr := w.manager()
		ctx := t.Context()
		if _, err := mgr.Install(ctx, InstallRequest{Name: "custom", Version: "1.0.0", NoAssets: true}); err != nil {
			t.Fatalf("install engine: %v", err)
		}
		cfgPath := e.paths.EngineConfigPath("custom")
		writeTestFile(t, cfgPath, []byte("voice = \"en\"\n"), 0o600)
		if _, err := mgr.Remove(ctx, RemoveRequest{Name: "custom", Purge: true}); err != nil {
			t.Fatalf("remove purge: %v", err)
		}
		if !pathExists(cfgPath) {
			t.Fatal("schema2 purge deleted runtime config")
		}
	})
}

func TestAssetJournalRecoveryPreservesPluginState(t *testing.T) {
	t.Run("rollback preserves plugin", func(t *testing.T) {
		w := newGenericAssetWorld(t, "1.0.0", "voice-small", "1.0.0", nil)
		e := w.e
		mgr := w.manager()
		ctx := t.Context()
		if _, err := mgr.Install(ctx, InstallRequest{Name: "custom", Version: "1.0.0", NoAssets: true}); err != nil {
			t.Fatalf("install engine: %v", err)
		}
		cfgPath := e.paths.EngineConfigPath("custom")
		if err := os.Remove(cfgPath); err != nil && !os.IsNotExist(err) {
			t.Fatalf("remove config: %v", err)
		}
		assetPath := filepath.Join(e.paths.EngineDataDir("custom"), "voice-small")
		runExpectingCrash(t, "pluginmgr.after-ledger", func() {
			_, _ = InstallAssets(ctx, mgr, AssetInstallRequest{
				Engine: "custom", Assets: []string{"voice-small"},
				InstallOptions: map[string]string{"model_tag": "large"},
			})
		})
		mustJournalPending(t, e)
		if !pathExists(assetPath) || !pathExists(AssetLedgerPath(e.paths, "custom")) {
			t.Fatal("crash point did not commit asset state")
		}
		err := mgr.withLock(ctx, func(_ *configedit.Service, rec *ReconcileResult) error {
			if rec == nil || len(rec.Events) != 1 || rec.Events[0].Action != "rolled_back" {
				t.Fatalf("recovery events = %+v", rec)
			}
			return nil
		})
		requireNoError(t, err, "recover asset rollback")
		mustNoJournal(t, e)
		if pathExists(assetPath) || pathExists(AssetLedgerPath(e.paths, "custom")) || pathExists(cfgPath) {
			t.Fatal("asset rollback left partial asset or seed state")
		}
		pluginLedger, has, lerr := LoadLedger(e.paths, "custom")
		if lerr != nil || !has || pluginLedger.Active != "1.0.0" {
			t.Fatalf("plugin ledger after asset rollback = %+v has=%v err=%v", pluginLedger, has, lerr)
		}
		if !pathExists(e.symlink("custom")) || !pathExists(e.versionDir("custom", "1.0.0")) {
			t.Fatal("asset rollback removed plugin activation state")
		}
	})

	t.Run("forward finalize preserves plugin", func(t *testing.T) {
		w := newGenericAssetWorld(t, "1.0.0", "voice-small", "1.0.0", nil)
		e := w.e
		mgr := w.manager()
		ctx := t.Context()
		if _, err := mgr.Install(ctx, InstallRequest{Name: "custom", Version: "1.0.0", NoAssets: true}); err != nil {
			t.Fatalf("install engine: %v", err)
		}
		assetPath := filepath.Join(e.paths.EngineDataDir("custom"), "voice-small")
		runExpectingCrash(t, "pluginmgr.FINALIZING", func() {
			_, _ = InstallAssets(ctx, mgr, AssetInstallRequest{
				Engine: "custom", Assets: []string{"voice-small"},
			})
		})
		mustJournalPending(t, e)
		err := mgr.withLock(ctx, func(_ *configedit.Service, rec *ReconcileResult) error {
			if rec == nil || len(rec.Events) != 1 || rec.Events[0].Action != "finalized" {
				t.Fatalf("recovery events = %+v", rec)
			}
			return nil
		})
		requireNoError(t, err, "recover asset finalize")
		mustNoJournal(t, e)
		if !pathExists(assetPath) {
			t.Fatal("forward recovery removed committed asset")
		}
		ledger, err := LoadAssetLedger(e.paths, "custom")
		if err != nil || ledger == nil || ledger.Assets["voice-small"] == nil {
			t.Fatalf("asset ledger after finalize = %+v err=%v", ledger, err)
		}
		pluginLedger, has, lerr := LoadLedger(e.paths, "custom")
		if lerr != nil || !has || pluginLedger.Active != "1.0.0" {
			t.Fatalf("plugin ledger after asset finalize = %+v has=%v err=%v", pluginLedger, has, lerr)
		}
	})
}

func TestPluginInstallAssetFailureRollsBackPlugin(t *testing.T) {
	badURL := "http://127.0.0.1:1/unreachable.tar.gz"
	w := newGenericAssetWorld(t, "1.0.0", "voice-small", "1.0.0", func(d *CatalogAssetDescriptor) {
		d.Artifacts[0].URL = badURL
	})
	e := w.e
	mgr := w.manager()
	ctx := t.Context()
	_, err := mgr.Install(ctx, InstallRequest{
		Name: "custom", Version: "1.0.0", Assets: []string{"voice-small"}, Offline: true,
	})
	if err == nil {
		t.Fatal("install with unreachable asset succeeded")
	}
	mustNoJournal(t, e)
	if pathExists(e.ledgerPath("custom")) || pathExists(e.symlink("custom")) ||
		pathExists(e.dropIn("custom")) || pathExists(e.versionDir("custom", "1.0.0")) ||
		pathExists(e.paths.EngineConfigPath("custom")) {
		t.Fatal("failed asset install left plugin state behind")
	}
}
