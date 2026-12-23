package pluginmgr

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"voicego/internal/configedit"
	"voicego/internal/testutil/failpoint"
)

type piperModelFixture struct {
	e         *testEnv
	modelsDir string
	models    []CatalogModelAsset
	cat       *Catalog
	index     string
}

func newModelArchiveAssets(t *testing.T, id, display string, recommended bool, content string) CatalogModelAsset {
	t.Helper()
	// Use wrapped helper entries from the extract tests.
	wrapped := wrappedBundleEntries(id)
	// Give each model distinct bytes so sha/size differ.
	for i := range wrapped {
		if wrapped[i].Typeflag == 0 && wrapped[i].Name == id+"/model.onnx" {
			wrapped[i].Body = []byte(content)
		}
	}
	archive := makeModelTarGz(t, wrapped)
	p := filepath.Join(t.TempDir(), id+".tar.gz")
	writeTestFile(t, p, archive, 0o644)
	return CatalogModelAsset{
		ID:          id,
		DisplayName: display,
		Language:    "en",
		Voice:       id,
		License:     "MIT",
		LicenseURL:  "https://example.test/license/" + id,
		Recommended: recommended,
		InstallPath: id,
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

func newPiperModelFixture(t *testing.T, sign bool) *piperModelFixture {
	t.Helper()
	e := newTestEnv(t)
	modelsDir := filepath.Join(e.parent, "models")
	bundle, _ := e.bundle(bundleSpec{
		Engine:   "piper",
		Version:  "1.0.0",
		Sign:     true,
		Template: "models_path = \"\"\nvoice = \"en\"\n",
		Runtime: &ManifestRuntime{Requirements: []Requirement{{
			ID: "piper_models", Kind: "model_dir", ConfigKey: "models_path",
			ProvidedBy: []string{"user"}, Default: modelsDir,
		}}},
	})
	models := []CatalogModelAsset{
		newModelArchiveAssets(t, "voice-a", "Voice A", true, "onnx-voice-a"),
		newModelArchiveAssets(t, "voice-b", "Voice B", false, "onnx-voice-b"),
	}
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
	return &piperModelFixture{e: e, modelsDir: modelsDir, models: models, cat: cat, index: idx}
}

func (f *piperModelFixture) manager(adjust ...func(*Options)) *Manager {
	return catalogMgr(f.e, f.index, adjust...)
}

func (f *piperModelFixture) modelTarget(id string) string {
	return filepath.Join(f.modelsDir, id)
}

func TestInstallPiperModelsHappyPathInfoAndReinstall(t *testing.T) {
	f := newPiperModelFixture(t, true)
	e := f.e
	mgr := f.manager()
	res, err := mgr.Install(t.Context(), InstallRequest{Name: "piper", Yes: true})
	requireNoError(t, err, "install piper with default recommended model")
	if !res.Changed || res.ModelsPath != f.modelsDir || len(res.Models) != 1 {
		t.Fatalf("install result = %+v", res)
	}
	im := res.Models[0]
	if im.ID != "voice-a" || !im.Recommended || !im.Changed || im.AlreadyInstalled || im.License != "MIT" || im.Path != f.modelTarget("voice-a") {
		t.Fatalf("installed model = %+v", im)
	}
	if pathExists(f.modelTarget("voice-b")) {
		t.Fatal("non-recommended model was installed by default")
	}
	markerA := filepath.Join(f.modelTarget("voice-a"), modelMarkerName)
	if !pathExists(markerA) || !pathExists(filepath.Join(f.modelTarget("voice-a"), "model.onnx")) {
		t.Fatal("model directory/marker missing")
	}
	// Seeded config resolves models_path.
	cfgPath := e.paths.EngineConfigPath("piper")
	cfgData, err := os.ReadFile(cfgPath)
	requireNoError(t, err, "read seeded config")
	if !strings.Contains(string(cfgData), "models_path = "+strconv.Quote(f.modelsDir)) {
		t.Fatalf("seeded config missing resolved models_path: %s", cfgData)
	}
	// Preflight satisfied by staged models.
	if res.Requirements == nil {
		t.Fatal("requirements missing")
	}
	satisfied := false
	for _, rq := range res.Requirements.Requirements {
		if rq.Kind == "model_dir" && rq.Satisfied {
			satisfied = true
		}
	}
	if !satisfied {
		t.Fatalf("model_dir requirement not satisfied by staged models: %+v", res.Requirements)
	}
	ledger, err := LoadModelLedger(e.paths, "piper")
	requireNoError(t, err, "load model ledger")
	if ledger == nil || len(ledger.Models) != 1 {
		t.Fatalf("model ledger = %+v", ledger)
	}
	entry := ledger.Models[0]
	if entry.ModelID != "voice-a" || entry.CatalogKeyID != e.keyID || entry.Plugin != "piper" || entry.PluginVersion != "1.0.0" || entry.Path != f.modelTarget("voice-a") || entry.Size != f.models[0].Assets[0].Size {
		t.Fatalf("model ledger entry = %+v", entry)
	}

	// Info exposes catalog entries and installed/managed state.
	info, err := mgr.Info(t.Context(), "piper", InfoOptions{})
	requireNoError(t, err, "info piper")
	if info.ModelsPath != f.modelsDir || len(info.Models) != 2 {
		t.Fatalf("info models = %+v path %q", info.Models, info.ModelsPath)
	}
	if info.Models[0].ID != "voice-a" || !info.Models[0].Installed || !info.Models[0].Managed || !info.Models[0].Available || info.Models[0].Status != "installed" || !info.Models[0].Recommended || info.Models[0].LicenseURL == "" || info.Models[0].Destination != f.modelTarget("voice-a") {
		t.Fatalf("info installed model = %+v", info.Models[0])
	}
	if info.Models[1].ID != "voice-b" || info.Models[1].Installed || info.Models[1].Status != "available" || info.Models[1].Recommended {
		t.Fatalf("info available model = %+v", info.Models[1])
	}

	// Same-sha reinstall after removing the engine is an idempotent no-op for
	// the model (no rewrite, no marker change), even offline from cache.
	_, err = mgr.Remove(t.Context(), RemoveRequest{Name: "piper", NoReload: true})
	requireNoError(t, err, "remove piper")
	originalMarker, err := os.ReadFile(markerA)
	requireNoError(t, err, "read marker")
	originalLedger := *ledger
	offlineMgr := f.manager(func(o *Options) { o.Offline = true })
	res, err = offlineMgr.Install(t.Context(), InstallRequest{Name: "piper", Yes: true})
	requireNoError(t, err, "offline reinstall piper")
	if len(res.Models) != 1 || res.Models[0].ID != "voice-a" || !res.Models[0].AlreadyInstalled || res.Models[0].Changed {
		t.Fatalf("reinstall models = %+v", res.Models)
	}
	gotMarker, err := os.ReadFile(markerA)
	requireNoError(t, err, "read marker after reinstall")
	if string(gotMarker) != string(originalMarker) {
		t.Fatal("same-sha model reinstall rewrote marker")
	}
	gotLedger, err := LoadModelLedger(e.paths, "piper")
	requireNoError(t, err, "load ledger after reinstall")
	if gotLedger == nil || len(gotLedger.Models) != 1 || gotLedger.Models[0].InstalledAt != originalLedger.Models[0].InstalledAt {
		t.Fatalf("model ledger changed on reinstall: %+v", gotLedger)
	}

	// Modifying the managed tree is detected by info.
	requireNoError(t, os.WriteFile(filepath.Join(f.modelTarget("voice-a"), "model.onnx"), []byte("tampered"), 0o644), "tamper model")
	info, err = mgr.Info(t.Context(), "piper", InfoOptions{})
	requireNoError(t, err, "info after tamper")
	if !info.Models[0].Modified || info.Models[0].Status != "modified" {
		t.Fatalf("info tampered model = %+v", info.Models[0])
	}
}

func TestInstallPiperModelFlagsAndConsent(t *testing.T) {
	t.Run("noninteractive consent required", func(t *testing.T) {
		f := newPiperModelFixture(t, true)
		mgr := f.manager()
		_, err := mgr.Install(t.Context(), InstallRequest{Name: "piper"})
		assertExitCode(t, err, configedit.ExitUsage)
		if !strings.Contains(err.Error(), "--yes") || !strings.Contains(err.Error(), "--model") {
			t.Fatalf("consent error = %v", err)
		}
		if _, has, _ := LoadLedger(f.e.paths, "piper"); has {
			t.Fatal("plugin installed without consent")
		}
		if pathExists(f.modelTarget("voice-a")) || pathExists(ModelLedgerPath(f.e.paths, "piper")) {
			t.Fatal("model state created without consent")
		}
	})

	t.Run("interactive abort leaves state unchanged", func(t *testing.T) {
		f := newPiperModelFixture(t, true)
		mgr := f.manager()
		sentinel := errors.New("user aborted")
		called := false
		_, err := mgr.Install(t.Context(), InstallRequest{
			Name: "piper", Interactive: true,
			ConfirmModels: func(plan *InstallModelPlan) error {
				called = true
				if len(plan.SelectedIDs) != 1 || plan.SelectedIDs[0] != "voice-a" || plan.TotalBytes != f.models[0].Assets[0].Size {
					t.Fatalf("confirm plan = %+v", plan)
				}
				return sentinel
			},
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("abort error = %v", err)
		}
		if !called {
			t.Fatal("ConfirmModels not called")
		}
		if pathExists(f.modelTarget("voice-a")) || pathExists(ModelLedgerPath(f.e.paths, "piper")) {
			t.Fatal("aborted install created model state")
		}
		if _, has, _ := LoadLedger(f.e.paths, "piper"); has {
			t.Fatal("aborted install installed plugin")
		}
	})

	t.Run("interactive with yes lists plan and installs", func(t *testing.T) {
		f := newPiperModelFixture(t, true)
		mgr := f.manager()
		called := false
		res, err := mgr.Install(t.Context(), InstallRequest{
			Name: "piper", Yes: true, Interactive: true,
			ConfirmModels: func(plan *InstallModelPlan) error {
				called = true
				if len(plan.SelectedIDs) != 1 {
					t.Fatalf("plan = %+v", plan)
				}
				return nil
			},
		})
		requireNoError(t, err, "interactive --yes install")
		if !called || len(res.Models) != 1 || !res.Models[0].Changed {
			t.Fatalf("called=%v result=%+v", called, res)
		}
	})

	t.Run("explicit model selection", func(t *testing.T) {
		f := newPiperModelFixture(t, true)
		mgr := f.manager()
		res, err := mgr.Install(t.Context(), InstallRequest{Name: "piper", Models: []string{"voice-b"}})
		requireNoError(t, err, "explicit model noninteractive")
		if len(res.Models) != 1 || res.Models[0].ID != "voice-b" || pathExists(f.modelTarget("voice-a")) {
			t.Fatalf("explicit install = %+v", res.Models)
		}
		if !pathExists(f.modelTarget("voice-b")) {
			t.Fatal("explicit model target missing")
		}
	})

	t.Run("all models", func(t *testing.T) {
		f := newPiperModelFixture(t, true)
		mgr := f.manager()
		res, err := mgr.Install(t.Context(), InstallRequest{Name: "piper", AllModels: true})
		requireNoError(t, err, "all models noninteractive")
		if len(res.Models) != 2 || !pathExists(f.modelTarget("voice-a")) || !pathExists(f.modelTarget("voice-b")) {
			t.Fatalf("all models = %+v", res.Models)
		}
	})

	t.Run("conflicting and unknown flags", func(t *testing.T) {
		f := newPiperModelFixture(t, true)
		mgr := f.manager()
		cases := []InstallRequest{
			{Name: "piper", Models: []string{"voice-a"}, NoModels: true},
			{Name: "piper", AllModels: true, Models: []string{"voice-a"}},
			{Name: "piper", Models: []string{"does-not-exist"}},
			{Name: "piper", Models: []string{""}},
		}
		for _, req := range cases {
			_, err := mgr.Install(t.Context(), req)
			assertExitCode(t, err, configedit.ExitUsage)
			if pathExists(ModelLedgerPath(f.e.paths, "piper")) || pathExists(f.modelTarget("voice-a")) {
				t.Fatalf("usage error %v left model state", err)
			}
		}
		// Model flags are rejected for local bundle installs.
		local, _ := f.e.bundle(bundleSpec{Engine: "localp", Version: "1.0.0", Sign: true})
		_, err := mgr.Install(t.Context(), InstallRequest{File: local, Models: []string{"voice-a"}, Yes: true})
		assertExitCode(t, err, configedit.ExitUsage)
	})

	t.Run("no-models requires usable user models_path", func(t *testing.T) {
		f := newPiperModelFixture(t, true)
		mgr := f.manager()
		_, err := mgr.Install(t.Context(), InstallRequest{Name: "piper", NoModels: true})
		assertExitCode(t, err, configedit.ExitRuntime)
		if pathExists(ModelLedgerPath(f.e.paths, "piper")) || pathExists(f.modelTarget("voice-a")) {
			t.Fatal("--no-models created model state")
		}
		if _, has, _ := LoadLedger(f.e.paths, "piper"); has {
			t.Fatal("--no-models installed plugin despite preflight failure")
		}

		// With an existing config pointing at a usable directory, --no-models
		// succeeds without downloading or touching models.
		f2 := newPiperModelFixture(t, true)
		custom := filepath.Join(f2.e.parent, "custom-models")
		writeTestFile(t, filepath.Join(custom, "model.onnx"), []byte("existing"), 0o644)
		writeTestFile(t, filepath.Join(custom, "tokens.txt"), []byte("tokens"), 0o644)
		writeTestFile(t, filepath.Join(custom, "espeak-ng-data", "phontab"), []byte("data"), 0o644)
		cfg := f2.e.paths.EngineConfigPath("piper")
		writeTestFile(t, cfg, []byte("models_path = "+strconv.Quote(custom)+"\nvoice = \"en\"\n"), 0o600)
		res, err := f2.manager().Install(t.Context(), InstallRequest{Name: "piper", NoModels: true})
		requireNoError(t, err, "--no-models with usable path")
		if len(res.Models) != 0 || res.ModelsPath != custom {
			t.Fatalf("--no-models result = %+v", res)
		}
		if pathExists(ModelLedgerPath(f2.e.paths, "piper")) {
			t.Fatal("--no-models wrote model ledger")
		}
		if !pathExists(filepath.Join(custom, "model.onnx")) {
			t.Fatal("--no-models touched existing model dir")
		}
	})
}

func TestInstallPiperModelTrustGate(t *testing.T) {
	f := newPiperModelFixture(t, false)
	mgr := f.manager(func(o *Options) { o.AllowUnsigned = true })
	_, err := mgr.Install(t.Context(), InstallRequest{Name: "piper", Yes: true})
	assertExitCode(t, err, configedit.ExitUsage)
	if err == nil || !strings.Contains(err.Error(), "refusing to download models from an unsigned catalog") {
		t.Fatalf("trust error = %v", err)
	}
	if pathExists(f.modelTarget("voice-a")) || pathExists(ModelLedgerPath(f.e.paths, "piper")) {
		t.Fatal("unsigned catalog created model state")
	}
	if _, has, _ := LoadLedger(f.e.paths, "piper"); has {
		t.Fatal("unsigned catalog installed plugin")
	}
	// The plugin bundle may be fetched into the shared download cache before
	// the model trust gate runs, but no model archive may be downloaded.
	if pathExists(filepath.Join(f.e.paths.DownloadsDir(), f.models[0].Assets[0].SHA256)) {
		t.Fatal("unsigned catalog downloaded a model archive")
	}

	// Explicit model selection is refused too.
	_, err = mgr.Install(t.Context(), InstallRequest{Name: "piper", Models: []string{"voice-b"}})
	assertExitCode(t, err, configedit.ExitUsage)
	if err == nil || !strings.Contains(err.Error(), "refusing to download models") {
		t.Fatalf("explicit trust error = %v", err)
	}
}

func TestInstallPiperModelDryRun(t *testing.T) {
	f := newPiperModelFixture(t, true)
	mgr := f.manager()
	res, err := mgr.Install(t.Context(), InstallRequest{Name: "piper", DryRun: true})
	requireNoError(t, err, "dry-run")
	if !res.DryRun || res.Plan == nil || res.Plan.Models == nil {
		t.Fatalf("dry-run result = %+v", res)
	}
	plan := res.Plan.Models
	if plan.ModelsPath != f.modelsDir || len(plan.Models) != 2 || len(plan.SelectedIDs) != 1 || plan.SelectedIDs[0] != "voice-a" {
		t.Fatalf("dry-run model plan = %+v", plan)
	}
	if plan.TotalBytes != f.models[0].Assets[0].Size || plan.Models[0].License != "MIT" || plan.Models[0].LicenseURL == "" || plan.Models[0].Destination != f.modelTarget("voice-a") || !plan.Models[0].Recommended || !plan.Models[0].Selected {
		t.Fatalf("dry-run plan entry = %+v", plan.Models[0])
	}
	if plan.Models[1].Selected || !plan.Models[0].Selected {
		t.Fatalf("dry-run selection flags = %+v", plan.Models)
	}
	if pathExists(f.modelsDir) || pathExists(ModelLedgerPath(f.e.paths, "piper")) {
		t.Fatal("dry-run wrote model state")
	}
	if entries, _ := os.ReadDir(f.e.paths.DownloadsDir()); len(entries) > 0 {
		t.Fatalf("dry-run downloaded assets: %v", entries)
	}
	if _, has, _ := LoadLedger(f.e.paths, "piper"); has {
		t.Fatal("dry-run installed plugin")
	}
	if pathExists(f.e.paths.EngineConfigPath("piper")) {
		t.Fatal("dry-run wrote config")
	}

	// Explicit model changes the plan selection.
	res, err = mgr.Install(t.Context(), InstallRequest{Name: "piper", DryRun: true, Models: []string{"voice-b"}})
	requireNoError(t, err, "dry-run explicit")
	if len(res.Plan.Models.SelectedIDs) != 1 || res.Plan.Models.SelectedIDs[0] != "voice-b" || res.Plan.Models.TotalBytes != f.models[1].Assets[0].Size {
		t.Fatalf("dry-run explicit plan = %+v", res.Plan.Models)
	}

	// --no-models plan selects nothing and writes nothing.
	res, err = mgr.Install(t.Context(), InstallRequest{Name: "piper", DryRun: true, NoModels: true})
	requireNoError(t, err, "dry-run no-models")
	if !res.Plan.Models.NoModels || len(res.Plan.Models.SelectedIDs) != 0 || res.Plan.Models.TotalBytes != 0 {
		t.Fatalf("dry-run no-models plan = %+v", res.Plan.Models)
	}
}

func TestInstallPiperModelRollbackAndOffline(t *testing.T) {
	f := newPiperModelFixture(t, true)
	e := f.e
	mgr := f.manager()
	restore := failpointSetHook(func(name string) error {
		if name == "pluginmgr.after-models" {
			return errors.New("injected after-models failure")
		}
		return nil
	})
	_, err := mgr.Install(t.Context(), InstallRequest{Name: "piper", Yes: true})
	restore()
	if err == nil || !strings.Contains(err.Error(), "after-models") {
		t.Fatalf("failpoint install error = %v", err)
	}
	// Rollback removed model dirs, model ledger, config and engine activation.
	if pathExists(f.modelTarget("voice-a")) || pathExists(ModelLedgerPath(e.paths, "piper")) {
		t.Fatal("rollback left model state")
	}
	if pathExists(e.paths.EngineConfigPath("piper")) {
		t.Fatal("rollback left seeded config")
	}
	if _, has, _ := LoadLedger(e.paths, "piper"); has {
		t.Fatal("rollback left plugin ledger")
	}
	if pathExists(symlinkPath(mgr, "piper")) {
		t.Fatal("rollback left activation symlink")
	}
	if pending, _ := JournalStatus(e.paths); pending {
		t.Fatal("rollback left plugin journal")
	}
	// Model archive and engine bundle remain cached.
	if entries, _ := os.ReadDir(e.paths.DownloadsDir()); len(entries) < 2 {
		t.Fatalf("expected cached archives after rollback, got %v", entries)
	}

	// Offline install succeeds from the verified cache after rollback.
	offline := f.manager(func(o *Options) { o.Offline = true })
	res, err := offline.Install(t.Context(), InstallRequest{Name: "piper", Yes: true})
	requireNoError(t, err, "offline install from cache")
	if len(res.Models) != 1 || !res.Models[0].Changed || !pathExists(f.modelTarget("voice-a")) {
		t.Fatalf("offline result = %+v", res)
	}

	// Missing model cache offline is an operational failure with no state.
	f2 := newPiperModelFixture(t, true)
	mgr2 := f2.manager()
	restore = failpointSetHook(func(name string) error {
		if name == "pluginmgr.after-models" {
			return errors.New("injected")
		}
		return nil
	})
	_, _ = mgr2.Install(t.Context(), InstallRequest{Name: "piper", Yes: true})
	restore()
	cacheFile := filepath.Join(f2.e.paths.DownloadsDir(), f2.models[0].Assets[0].SHA256)
	requireNoError(t, os.Remove(cacheFile), "remove model cache")
	offline2 := f2.manager(func(o *Options) { o.Offline = true })
	_, err = offline2.Install(t.Context(), InstallRequest{Name: "piper", Yes: true})
	assertExitCode(t, err, configedit.ExitOperational)
	if pathExists(f2.modelTarget("voice-a")) || pathExists(ModelLedgerPath(f2.e.paths, "piper")) {
		t.Fatal("offline miss left state")
	}
	if _, has, _ := LoadLedger(f2.e.paths, "piper"); has {
		t.Fatal("offline miss installed plugin")
	}
}

func TestInstallPiperModelConflictsAndModified(t *testing.T) {
	t.Run("unmanaged target", func(t *testing.T) {
		f := newPiperModelFixture(t, true)
		precious := filepath.Join(f.modelTarget("voice-a"), "model.onnx")
		writeTestFile(t, precious, []byte("user model"), 0o644)
		_, err := f.manager().Install(t.Context(), InstallRequest{Name: "piper", Yes: true})
		assertExitCode(t, err, configedit.ExitConflict)
		if !strings.Contains(err.Error(), "unmanaged model directory") {
			t.Fatalf("conflict error = %v", err)
		}
		data, rerr := os.ReadFile(precious)
		requireNoError(t, rerr, "read precious model")
		if string(data) != "user model" {
			t.Fatal("unmanaged model was overwritten")
		}
		if _, has, _ := LoadLedger(f.e.paths, "piper"); has {
			t.Fatal("conflict installed plugin")
		}
		if pathExists(ModelLedgerPath(f.e.paths, "piper")) {
			t.Fatal("conflict wrote model ledger")
		}
	})

	t.Run("modified managed target", func(t *testing.T) {
		f := newPiperModelFixture(t, true)
		mgr := f.manager()
		_, err := mgr.Install(t.Context(), InstallRequest{Name: "piper", Yes: true})
		requireNoError(t, err, "initial install")
		targetFile := filepath.Join(f.modelTarget("voice-a"), "model.onnx")
		requireNoError(t, os.WriteFile(targetFile, []byte("user modified"), 0o644), "modify managed model")
		info, err := mgr.Info(t.Context(), "piper", InfoOptions{})
		requireNoError(t, err, "info modified")
		if len(info.Models) != 2 || !info.Models[0].Modified || info.Models[0].Status != "modified" {
			t.Fatalf("info modified state = %+v", info.Models)
		}
		_, err = mgr.Remove(t.Context(), RemoveRequest{Name: "piper", NoReload: true})
		requireNoError(t, err, "remove for reinstall")
		_, err = mgr.Install(t.Context(), InstallRequest{Name: "piper", Yes: true})
		assertExitCode(t, err, configedit.ExitConflict)
		if err == nil || !strings.Contains(err.Error(), "modified outside voicego") {
			t.Fatalf("modified conflict error = %v", err)
		}
		data, rerr := os.ReadFile(targetFile)
		requireNoError(t, rerr, "read modified file")
		if string(data) != "user modified" {
			t.Fatal("modified model was overwritten")
		}
		if _, has, _ := LoadLedger(f.e.paths, "piper"); has {
			t.Fatal("conflict reinstalled plugin")
		}
	})

	t.Run("missing marker", func(t *testing.T) {
		f := newPiperModelFixture(t, true)
		mgr := f.manager()
		_, err := mgr.Install(t.Context(), InstallRequest{Name: "piper", Yes: true})
		requireNoError(t, err, "initial install")
		requireNoError(t, os.Remove(filepath.Join(f.modelTarget("voice-a"), modelMarkerName)), "remove marker")
		_, err = mgr.Remove(t.Context(), RemoveRequest{Name: "piper", NoReload: true})
		requireNoError(t, err, "remove")
		_, err = mgr.Install(t.Context(), InstallRequest{Name: "piper", Yes: true})
		assertExitCode(t, err, configedit.ExitConflict)
		if err == nil || !strings.Contains(err.Error(), "marker") {
			t.Fatalf("missing marker conflict = %v", err)
		}
	})
}

func TestInstallPiperModelRollbackKeepsExistingConfig(t *testing.T) {
	f := newPiperModelFixture(t, true)
	e := f.e
	custom := filepath.Join(e.parent, "custom-models")
	cfg := e.paths.EngineConfigPath("piper")
	orig := []byte("models_path = " + strconv.Quote(custom) + "\nvoice = \"en\"\n")
	writeTestFile(t, filepath.Join(custom, "keep.txt"), []byte("dummy"), 0o644)
	writeTestFile(t, cfg, orig, 0o600)
	mgr := f.manager()
	restore := failpointSetHook(func(name string) error {
		if name == "pluginmgr.after-config" {
			return errors.New("injected config failure")
		}
		return nil
	})
	_, err := mgr.Install(t.Context(), InstallRequest{Name: "piper", Yes: true})
	restore()
	if err == nil {
		t.Fatal("expected failpoint error")
	}
	got, err := os.ReadFile(cfg)
	requireNoError(t, err, "read config after rollback")
	if string(got) != string(orig) {
		t.Fatalf("config changed after rollback:\n%s", got)
	}
	if pathExists(filepath.Join(custom, "voice-a")) || pathExists(ModelLedgerPath(e.paths, "piper")) {
		t.Fatal("rollback left model state")
	}
	if data, err := os.ReadFile(filepath.Join(custom, "keep.txt")); err != nil || string(data) != "dummy" {
		t.Fatalf("existing user file changed: %v %q", err, data)
	}
}

func failpointSetHook(fn failpoint.HookFunc) func() {
	return failpoint.SetHook(fn)
}

func TestRecoveryRollsBackModelTransactionAfterCrash(t *testing.T) {
	f := newPiperModelFixture(t, true)
	mgr := f.manager()
	runExpectingCrash(t, "pluginmgr.after-models", func() {
		_, _ = mgr.Install(t.Context(), InstallRequest{Name: "piper", Yes: true})
	})
	mustJournalPending(t, f.e)
	if !pathExists(f.modelTarget("voice-a")) || !pathExists(ModelLedgerPath(f.e.paths, "piper")) {
		t.Fatal("crash fixture did not reach committed model state")
	}

	gamma := gammaBundle(t, f.e)
	next := f.manager()
	triggerRecoveryWithGamma(t, next, gamma)
	mustNoJournal(t, f.e)
	if pathExists(f.modelTarget("voice-a")) {
		t.Fatal("recovery left model target")
	}
	if pathExists(ModelLedgerPath(f.e.paths, "piper")) {
		t.Fatal("recovery left model ledger")
	}
	if pathExists(f.e.paths.EngineConfigPath("piper")) {
		t.Fatal("recovery left seeded piper config")
	}
	if pathExists(symlinkPath(next, "piper")) {
		t.Fatal("recovery left piper activation")
	}
	if _, has, _ := LoadLedger(f.e.paths, "piper"); has {
		t.Fatal("recovery left piper plugin ledger")
	}
	if _, err := os.Lstat(symlinkPath(next, "gamma")); err != nil {
		t.Fatalf("gamma install after recovery failed: %v", err)
	}
}
