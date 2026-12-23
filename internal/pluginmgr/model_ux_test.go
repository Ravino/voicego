package pluginmgr

import (
	"archive/tar"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/BurntSushi/toml"

	"voicego/internal/configedit"
	"voicego/internal/testutil"
)

var (
	piperUXBinaryOnce sync.Once
	piperUXBinaryData []byte
	piperUXBinaryErr  error
)

// shippedPiperBinary builds the real default (stub-backend) piper engine once
// per test process so model-context installs can run the actual conformance
// suite against the shipped template and model layout.
func shippedPiperBinary(t *testing.T) []byte {
	t.Helper()
	root := testutil.ModuleRoot(t)
	piperUXBinaryOnce.Do(func() {
		dir, err := os.MkdirTemp("", "vg-piperbin-")
		if err != nil {
			piperUXBinaryErr = err
			return
		}
		defer os.RemoveAll(dir)
		out := filepath.Join(dir, "voicego-engine-piper")
		cmd := exec.Command("go", "build", "-o", out, "./cmd/voicego-engine-piper")
		cmd.Dir = root
		if b, berr := cmd.CombinedOutput(); berr != nil {
			piperUXBinaryErr = &piperBuildError{msg: strings.TrimSpace(string(b)), err: berr}
			return
		}
		data, rerr := os.ReadFile(out)
		if rerr != nil {
			piperUXBinaryErr = rerr
			return
		}
		piperUXBinaryData = data
	})
	if piperUXBinaryErr != nil {
		t.Fatalf("build shipped piper engine: %v", piperUXBinaryErr)
	}
	return piperUXBinaryData
}

type piperBuildError struct {
	msg string
	err error
}

func (e *piperBuildError) Error() string { return e.err.Error() + ": " + e.msg }

func shippedPiperTemplate(t *testing.T) string {
	t.Helper()
	root := testutil.ModuleRoot(t)
	data, err := os.ReadFile(filepath.Join(root, "cmd", "voicego-engine-piper", "piper.example.toml"))
	requireNoError(t, err, "read shipped piper template")
	return string(data)
}

func piperVoiceTarEntries(voice, bundleDir string) []modelTarSpec {
	return []modelTarSpec{
		{Name: bundleDir, Mode: 0o755, Typeflag: tar.TypeDir},
		{Name: bundleDir + "/" + voice + ".onnx", Mode: 0o644, Body: []byte("onnx-" + voice)},
		{Name: bundleDir + "/" + voice + ".onnx.json", Mode: 0o644, Body: []byte(`{"audio":{"sample_rate":22050},"language":{"code":"` + voice[:5] + `","family":"ru","region":"RU"}}`)},
		{Name: bundleDir + "/tokens.txt", Mode: 0o644, Body: []byte("tokens")},
		{Name: bundleDir + "/espeak-ng-data", Mode: 0o755, Typeflag: tar.TypeDir},
		{Name: bundleDir + "/espeak-ng-data/voice", Mode: 0o644, Body: []byte("espeak")},
	}
}

func newPiperVoiceCatalogModel(t *testing.T, id, voice, display, language, installPath string, recommended bool) CatalogModelAsset {
	t.Helper()
	archive := makeModelTarGz(t, piperVoiceTarEntries(voice, installPath))
	p := filepath.Join(t.TempDir(), id+".tar.gz")
	writeTestFile(t, p, archive, 0o644)
	return CatalogModelAsset{
		ID:          id,
		DisplayName: display,
		Language:    language,
		Voice:       voice,
		License:     "MIT",
		LicenseURL:  "https://example.test/license/" + id,
		Recommended: recommended,
		InstallPath: installPath,
		Assets: []CatalogAsset{{
			Variant: "bundled",
			OS:      "linux",
			Arch:    "amd64",
			URL:     "file://" + p,
			SHA256:  sha256HexBytes(archive),
			Size:    int64(len(archive)),
			Format:  ModelAssetFormatTarGz,
		}},
	}
}

type piperUXFixture struct {
	e         *testEnv
	modelsDir string
	models    []CatalogModelAsset
	cat       *Catalog
	index     string
}

func newPiperUXFixture(t *testing.T, sign bool, template string, binary []byte, models []CatalogModelAsset) *piperUXFixture {
	t.Helper()
	e := newTestEnv(t)
	modelsDir := filepath.Join(e.parent, "models")
	bundle, _ := e.bundle(bundleSpec{
		Engine:   "piper",
		Version:  "1.0.0",
		Sign:     true,
		Binary:   binary,
		Template: template,
		Runtime: &ManifestRuntime{Requirements: []Requirement{{
			ID: "piper_models", Kind: "model_dir", ConfigKey: "models_path",
			ProvidedBy: []string{"user"}, Default: modelsDir,
		}}},
	})
	cat := buildCatalogFixture(t, catalogPluginSpec{
		Key:          "piper",
		PublisherKey: e.pubB64,
		SourceRepo:   "https://example.test/repo",
		Versions:     map[string]string{"1.0.0": bundle},
	})
	p := cat.Plugins["piper"]
	v := p.Versions["1.0.0"]
	v.ModelAssets = models
	v.ModelRequirements = []byte(`{"kind":"model_dir","config_key":"models_path","default":"` + modelsDir + `"}`)
	p.Versions["1.0.0"] = v
	cat.Plugins["piper"] = p
	idx, _, _ := e.catalog(cat, sign)
	return &piperUXFixture{e: e, modelsDir: modelsDir, models: models, cat: cat, index: idx}
}

func (f *piperUXFixture) manager(adjust ...func(*Options)) *Manager {
	return catalogMgr(f.e, f.index, adjust...)
}

func TestInstallPiperShippedTemplateCleanHome(t *testing.T) {
	template := shippedPiperTemplate(t)
	binary := shippedPiperBinary(t)
	model := newPiperVoiceCatalogModel(t, "piper-ru_RU-irina-medium", "ru_RU-irina-medium", "Russian (Irina, medium)", "ru-RU", "vits-piper-ru_RU-irina-medium", true)
	f := newPiperUXFixture(t, true, template, binary, []CatalogModelAsset{model})

	mgr := f.manager(func(o *Options) { o.NoCheck = false })
	res, err := mgr.Install(t.Context(), InstallRequest{Name: "piper", Yes: true})
	requireNoError(t, err, "clean-home install piper with shipped template and recommended model")
	if !res.Changed || res.ModelsPath != f.modelsDir || len(res.Models) != 1 {
		t.Fatalf("install result = %+v", res)
	}
	im := res.Models[0]
	wantTarget := filepath.Join(f.modelsDir, "vits-piper-ru_RU-irina-medium")
	if im.ID != model.ID || im.Voice != model.Voice || !im.Changed || im.AlreadyInstalled || im.Path != wantTarget {
		t.Fatalf("installed model = %+v", im)
	}
	if !pathExists(filepath.Join(wantTarget, "ru_RU-irina-medium.onnx")) ||
		!pathExists(filepath.Join(wantTarget, "tokens.txt")) ||
		!pathExists(filepath.Join(wantTarget, "espeak-ng-data")) {
		t.Fatal("installed piper model bundle missing files")
	}

	cfgPath := f.e.paths.EngineConfigPath("piper")
	cfgData, err := os.ReadFile(cfgPath)
	requireNoError(t, err, "read seeded piper config")
	text := string(cfgData)
	wantPath := "models_path = " + strconv.Quote(f.modelsDir)
	wantVoice := "default_voice = " + strconv.Quote(model.Voice)
	if !strings.Contains(text, wantPath) {
		t.Fatalf("seeded config missing effective models_path %q", wantPath)
	}
	if !strings.Contains(text, wantVoice) {
		t.Fatalf("seeded config missing reconciled default_voice %q", wantVoice)
	}
	if strings.Contains(text, "\ndefault_voice = \"en_US-amy-low\"") {
		t.Fatal("seeded config kept stale default_voice en_US-amy-low")
	}
	cfgMap := map[string]any{}
	_, derr := toml.Decode(string(cfgData), &cfgMap)
	requireNoError(t, derr, "decode seeded piper config")
	if got, _ := lookupConfigValue(cfgMap, "models_path"); got != f.modelsDir {
		t.Fatalf("seeded models_path = %#v, want %q", got, f.modelsDir)
	}
	if got, _ := lookupConfigValue(cfgMap, "default_voice"); got != model.Voice {
		t.Fatalf("seeded default_voice = %#v, want %q", got, model.Voice)
	}
	if got, _ := lookupConfigValue(cfgMap, "default_language"); got != model.Language {
		t.Fatalf("seeded default_language = %#v, want %q", got, model.Language)
	}
}

func TestInstallPiperShippedTemplateExistingCustomModelsPath(t *testing.T) {
	template := shippedPiperTemplate(t)
	binary := shippedPiperBinary(t)
	model := newPiperVoiceCatalogModel(t, "piper-ru_RU-irina-medium", "ru_RU-irina-medium", "Russian (Irina, medium)", "ru-RU", "vits-piper-ru_RU-irina-medium", true)
	f := newPiperUXFixture(t, true, template, binary, []CatalogModelAsset{model})

	custom := filepath.Join(f.e.parent, "custom-piper-models")
	cfgPath := f.e.paths.EngineConfigPath("piper")
	customCfg := strings.Replace(template, "models_path = \"\"", "models_path = "+strconv.Quote(custom), 1)
	customCfg = strings.Replace(customCfg, "default_voice = \"en_US-amy-low\"", "default_voice = "+strconv.Quote(model.Voice), 1)
	customCfg = strings.Replace(customCfg, "default_language = \"en-US\"", "default_language = "+strconv.Quote(model.Language), 1)
	writeTestFile(t, cfgPath, []byte(customCfg), 0o600)

	res, err := f.manager(func(o *Options) { o.NoCheck = false }).Install(t.Context(), InstallRequest{Name: "piper", Yes: true})
	requireNoError(t, err, "install piper with existing custom models_path")
	wantTarget := filepath.Join(custom, "vits-piper-ru_RU-irina-medium")
	if res.ModelsPath != custom || len(res.Models) != 1 || res.Models[0].Path != wantTarget {
		t.Fatalf("custom models_path result = %+v", res)
	}
	if !pathExists(filepath.Join(wantTarget, "ru_RU-irina-medium.onnx")) {
		t.Fatal("model not installed under custom models_path")
	}
	if pathExists(filepath.Join(f.modelsDir, "vits-piper-ru_RU-irina-medium")) {
		t.Fatal("model also installed under default models_path")
	}
	gotCfg, err := os.ReadFile(cfgPath)
	requireNoError(t, err, "read existing custom config")
	if string(gotCfg) != customCfg {
		t.Fatal("existing custom piper config was modified by install")
	}
}

func TestInstallPiperShippedTemplateNoModelsValidCustomConfig(t *testing.T) {
	template := shippedPiperTemplate(t)
	binary := shippedPiperBinary(t)
	model := newPiperVoiceCatalogModel(t, "piper-ru_RU-irina-medium", "ru_RU-irina-medium", "Russian (Irina, medium)", "ru-RU", "vits-piper-ru_RU-irina-medium", true)
	f := newPiperUXFixture(t, true, template, binary, []CatalogModelAsset{model})

	custom := filepath.Join(f.e.parent, "custom-piper-models")
	existing := filepath.Join(custom, "vits-piper-en_US-amy-low")
	writeTestFile(t, filepath.Join(existing, "en_US-amy-low.onnx"), []byte("existing-onnx"), 0o644)
	writeTestFile(t, filepath.Join(existing, "en_US-amy-low.onnx.json"), []byte(`{"audio":{"sample_rate":16000},"language":{"code":"en_US","family":"en","region":"US"}}`), 0o644)
	writeTestFile(t, filepath.Join(existing, "tokens.txt"), []byte("tokens"), 0o644)
	writeTestFile(t, filepath.Join(existing, "espeak-ng-data", "phontab"), []byte("data"), 0o644)

	cfgPath := f.e.paths.EngineConfigPath("piper")
	customCfg := strings.Replace(template, "models_path = \"\"", "models_path = "+strconv.Quote(custom), 1)
	writeTestFile(t, cfgPath, []byte(customCfg), 0o600)

	res, err := f.manager(func(o *Options) { o.NoCheck = false }).Install(t.Context(), InstallRequest{Name: "piper", NoModels: true})
	requireNoError(t, err, "install piper --no-models with valid custom config")
	if len(res.Models) != 0 || res.ModelsPath != custom {
		t.Fatalf("--no-models result = %+v", res)
	}
	if pathExists(ModelLedgerPath(f.e.paths, "piper")) {
		t.Fatal("--no-models wrote model ledger")
	}
	if !pathExists(filepath.Join(existing, "en_US-amy-low.onnx")) {
		t.Fatal("--no-models touched existing model directory")
	}
	gotCfg, err := os.ReadFile(cfgPath)
	requireNoError(t, err, "read existing config after --no-models")
	if string(gotCfg) != customCfg {
		t.Fatal("--no-models modified existing config")
	}
}

func TestInstallPiperNoOpReinstallGates(t *testing.T) {
	t.Run("unsigned catalog offline no-op reinstall without yes", func(t *testing.T) {
		f := newPiperModelFixture(t, true)
		mgr := f.manager()
		_, err := mgr.Install(t.Context(), InstallRequest{Name: "piper", Yes: true})
		requireNoError(t, err, "initial signed install")
		_, err = mgr.Remove(t.Context(), RemoveRequest{Name: "piper", NoReload: true})
		requireNoError(t, err, "remove piper leaving models")

		// Rebuild the catalog index unsigned while keeping the model installed.
		unsignedIdx, _, _ := f.e.catalog(f.cat, false)
		unsignedMgr := catalogMgr(f.e, unsignedIdx, func(o *Options) { o.Offline = true })
		res, err := unsignedMgr.Install(t.Context(), InstallRequest{Name: "piper"})
		requireNoError(t, err, "unsigned offline no-op reinstall without --yes")
		if len(res.Models) != 1 || res.Models[0].ID != "voice-a" || !res.Models[0].AlreadyInstalled || res.Models[0].Changed {
			t.Fatalf("no-op reinstall result = %+v", res)
		}
	})

	t.Run("interactive no-op reinstall skips confirm callback", func(t *testing.T) {
		f := newPiperModelFixture(t, true)
		mgr := f.manager()
		_, err := mgr.Install(t.Context(), InstallRequest{Name: "piper", Yes: true})
		requireNoError(t, err, "initial install")
		_, err = mgr.Remove(t.Context(), RemoveRequest{Name: "piper", NoReload: true})
		requireNoError(t, err, "remove piper")
		called := false
		_, err = f.manager().Install(t.Context(), InstallRequest{
			Name: "piper", Interactive: true,
			ConfirmModels: func(plan *InstallModelPlan) error {
				called = true
				return nil
			},
		})
		requireNoError(t, err, "interactive no-op reinstall")
		if called {
			t.Fatal("ConfirmModels called for an already-installed no-op selection")
		}
	})

	t.Run("unsigned catalog still refuses actual download", func(t *testing.T) {
		f := newPiperModelFixture(t, false)
		unsignedIdx, _, _ := f.e.catalog(f.cat, false)
		mgr := catalogMgr(f.e, unsignedIdx, func(o *Options) { o.AllowUnsigned = true })
		_, err := mgr.Install(t.Context(), InstallRequest{Name: "piper", Yes: true})
		assertExitCode(t, err, configedit.ExitUsage)
		if pathExists(f.modelTarget("voice-a")) {
			t.Fatal("unsigned catalog installed a model download")
		}
	})
}

func TestInfoModelsLedgerVisibilityAcrossModelsPathChange(t *testing.T) {
	f := newPiperModelFixture(t, true)
	mgr := f.manager()
	_, err := mgr.Install(t.Context(), InstallRequest{Name: "piper", Yes: true})
	requireNoError(t, err, "install piper with model")
	oldTarget := f.modelTarget("voice-a")

	cfgPath := f.e.paths.EngineConfigPath("piper")
	cfgData, err := os.ReadFile(cfgPath)
	requireNoError(t, err, "read seeded config")
	newModels := filepath.Join(f.e.parent, "moved-models")
	updated := strings.Replace(string(cfgData), "models_path = "+strconv.Quote(f.modelsDir), "models_path = "+strconv.Quote(newModels), 1)
	if updated == string(cfgData) {
		t.Fatal("seeded config did not contain models_path")
	}
	requireNoError(t, os.WriteFile(cfgPath, []byte(updated), 0o600), "write changed models_path")

	info, err := mgr.Info(t.Context(), "piper", InfoOptions{})
	requireNoError(t, err, "info piper after models_path change")
	if info.ModelsPath != newModels {
		t.Fatalf("info models_path = %q, want %q", info.ModelsPath, newModels)
	}
	var catalogEntry, ledgerEntry *InfoModel
	for i := range info.Models {
		im := &info.Models[i]
		switch {
		case im.ID == "voice-a" && im.Path == filepath.Join(newModels, "voice-a"):
			catalogEntry = im
		case im.ID == "voice-a" && im.Path == oldTarget:
			ledgerEntry = im
		}
	}
	if catalogEntry == nil {
		t.Fatalf("info omitted catalog destination at new models_path: %+v", info.Models)
	}
	if catalogEntry.Installed || catalogEntry.Managed || catalogEntry.Status != "available" {
		t.Fatalf("new destination entry = %+v, want available", *catalogEntry)
	}
	if ledgerEntry == nil {
		t.Fatalf("info omitted still-managed copy at old path %q: %+v", oldTarget, info.Models)
	}
	if !ledgerEntry.Installed || !ledgerEntry.Managed || ledgerEntry.Status != "installed" || ledgerEntry.Destination != oldTarget || ledgerEntry.PluginVersion != "1.0.0" {
		t.Fatalf("old managed copy entry = %+v, want installed/managed ledger entry", *ledgerEntry)
	}
}

func TestInfoModelsLedgerOnlyMissingDirectory(t *testing.T) {
	f := newPiperModelFixture(t, true)
	mgr := f.manager()
	_, err := mgr.Install(t.Context(), InstallRequest{Name: "piper", Yes: true})
	requireNoError(t, err, "install piper with model")
	oldTarget := f.modelTarget("voice-a")
	requireNoError(t, os.RemoveAll(oldTarget), "remove managed model directory")

	// Catalog still advertises the model: its destination must report
	// missing/managed instead of available.
	info, err := mgr.Info(t.Context(), "piper", InfoOptions{})
	requireNoError(t, err, "info piper with missing managed dir")
	var got *InfoModel
	for i := range info.Models {
		if info.Models[i].ID == "voice-a" && info.Models[i].Path == oldTarget {
			got = &info.Models[i]
		}
	}
	if got == nil {
		t.Fatalf("info omitted missing managed model: %+v", info.Models)
	}
	if got.Installed || !got.Managed || got.Status != "missing" {
		t.Fatalf("missing managed model = %+v, want managed/missing", *got)
	}

	// Ledger-only view: catalog version without model_assets still surfaces
	// the lost managed directory as missing, never available.
	catNoModels := &Catalog{
		SchemaVersion: f.cat.SchemaVersion,
		GeneratedAt:   f.cat.GeneratedAt,
		Plugins:       map[string]CatalogPlugin{},
	}
	cp := f.cat.Plugins["piper"]
	cpVersions := map[string]CatalogVersion{}
	for ver, cv := range cp.Versions {
		cv.ModelAssets = nil
		cpVersions[ver] = cv
	}
	cp.Versions = cpVersions
	catNoModels.Plugins["piper"] = cp
	idxNoModels, _, _ := f.e.catalog(catNoModels, true)
	ledgerOnlyInfo, err := catalogMgr(f.e, idxNoModels).Info(t.Context(), "piper", InfoOptions{})
	requireNoError(t, err, "info piper ledger-only missing dir")
	var ledgerOnly []InfoModel
	for _, im := range ledgerOnlyInfo.Models {
		if im.ID == "voice-a" && im.Path == oldTarget {
			ledgerOnly = append(ledgerOnly, im)
		}
	}
	if len(ledgerOnly) != 1 {
		t.Fatalf("ledger-only info models = %+v, want one voice-a ledger entry", ledgerOnlyInfo.Models)
	}
	im := ledgerOnly[0]
	if im.Installed || im.Available || !im.Managed || im.Status != "missing" || im.Destination != oldTarget || im.PluginVersion != "1.0.0" {
		t.Fatalf("ledger-only missing dir entry = %+v, want managed/missing not available", im)
	}
}
