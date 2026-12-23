package pluginmgr

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"voicego/internal/configedit"
)

type genericAssetSpec struct {
	id      string
	version string
	content string
	mutate  func(*CatalogAssetDescriptor)
}

func writeGenericAssetArchive(t *testing.T, dir, id, version, content string) string {
	t.Helper()
	archive := filepath.Join(dir, id+"-"+version+".tar.gz")
	writeTarGzFixture(t, archive, []tarFixtureFile{
		{Name: "model.bin", Data: []byte(content), Mode: 0o644},
		{Name: "meta.json", Data: []byte(`{"version":"` + version + `"}`), Mode: 0o644},
	})
	return archive
}

func genericCatalogWithAssets(t *testing.T, e *testEnv, bundle, dir string, specs []genericAssetSpec) (string, []CatalogAssetDescriptor) {
	t.Helper()
	base := serveFixtureAssets(t, dir)
	var descs []CatalogAssetDescriptor
	for _, spec := range specs {
		archive := writeGenericAssetArchive(t, dir, spec.id, spec.version, spec.content)
		url := base + "/" + filepath.Base(archive)
		descs = append(descs, genericAssetDescriptor(t, spec.id, spec.version, archive, url, spec.mutate))
	}
	pluginDescs := append([]CatalogAssetDescriptor(nil), descs...)
	cat := buildCatalogFixture(t, catalogPluginSpec{
		Key: "custom", PublisherKey: e.pubB64, SourceRepo: "https://example.test/repo",
		Versions: map[string]string{"1.0.0": bundle}, Assets: pluginDescs,
	})
	index, _, _ := e.catalog(cat, true)
	return index, descs
}

func genericWorldWith(t *testing.T, specs []genericAssetSpec) (*testEnv, *Manager, string, string) {
	t.Helper()
	e := newTestEnv(t)
	bundle, _ := e.bundle(bundleSpec{
		Engine: "custom", Version: "1.0.0", Sign: true,
		Template: "voice = \"en\"\n", Schema: genericSchema(), Assets: genericAssetsManifest(), Runtime: genericRuntime(),
	})
	dir := filepath.Join(e.parent, "assets")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir assets: %v", err)
	}
	index, _ := genericCatalogWithAssets(t, e, bundle, dir, specs)
	mgr := catalogMgr(e, index, func(o *Options) { o.Host = genericTestHost() })
	if _, err := mgr.Install(t.Context(), InstallRequest{Name: "custom", Version: "1.0.0", NoAssets: true}); err != nil {
		t.Fatalf("install engine: %v", err)
	}
	return e, mgr, bundle, dir
}

func TestAssetInstallModifiedUnmanagedForceAndIdempotence(t *testing.T) {
	e, mgr, _, _ := genericWorldWith(t, []genericAssetSpec{{id: "voice-small", version: "1.0.0", content: "model-v1"}})
	ctx := t.Context()
	cfgPath := e.paths.EngineConfigPath("custom")
	assetPath := filepath.Join(e.paths.EngineDataDir("custom"), "voice-small")

	res, err := InstallAssets(ctx, mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"voice-small"}})
	requireNoError(t, err, "install asset")
	entry := res.Assets[0]
	if entry.Action != "install" || !entry.Installed || entry.Chosen == nil || entry.Chosen.Variant != "data" {
		t.Fatalf("install result = %+v", entry)
	}
	ledgerBefore, err := LoadAssetLedger(e.paths, "custom")
	requireNoError(t, err, "load ledger")
	before := ledgerBefore.Assets["voice-small"]
	digest := before.TreeDigest
	cfgBefore, err := os.ReadFile(cfgPath)
	requireNoError(t, err, "read config")

	// Same artifact and options: idempotent no-op.
	again, err := InstallAssets(ctx, mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"voice-small"}})
	requireNoError(t, err, "reinstall same asset")
	if again.Changed || again.Assets[0].Action != "none" || again.Assets[0].Message == "" {
		t.Fatalf("same-hash install = %+v", again)
	}
	ledgerAfter, err := LoadAssetLedger(e.paths, "custom")
	requireNoError(t, err, "load ledger after no-op")
	if ledgerAfter.Assets["voice-small"].TreeDigest != digest {
		t.Fatal("idempotent install changed tree digest")
	}
	cfgAfter, err := os.ReadFile(cfgPath)
	requireNoError(t, err, "read config after no-op")
	if string(cfgAfter) != string(cfgBefore) {
		t.Fatalf("idempotent install changed config: %q", cfgAfter)
	}

	// Modify the managed tree: detect modified, require --force to overwrite.
	requireNoError(t, os.WriteFile(filepath.Join(assetPath, "model.bin"), []byte("tampered"), 0o644), "tamper asset")
	ver, err := VerifyAssets(ctx, mgr, AssetVerifyRequest{Engine: "custom"})
	requireNoError(t, err, "verify modified asset")
	if ver.OK || len(ver.Assets) != 1 || ver.Assets[0].OK || ver.Assets[0].State != AssetStateModified {
		t.Fatalf("verify modified = %+v", ver)
	}
	if _, err := InstallAssets(ctx, mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"voice-small"}}); err == nil {
		t.Fatal("reinstall over modified tree succeeded without force")
	} else {
		assertExitCode(t, err, configedit.ExitConflict)
	}
	got, _ := os.ReadFile(filepath.Join(assetPath, "model.bin"))
	if string(got) != "tampered" {
		t.Fatal("conflict overwrote modified tree")
	}
	repaired, err := InstallAssets(ctx, mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"voice-small"}, Force: true})
	requireNoError(t, err, "force reinstall modified asset")
	if repaired.Assets[0].Action != "reinstall" {
		t.Fatalf("force repair action = %+v", repaired.Assets[0])
	}
	got, _ = os.ReadFile(filepath.Join(assetPath, "model.bin"))
	if string(got) != "model-v1" {
		t.Fatalf("force repair did not restore tree: %q", got)
	}
	cfgRepaired, _ := os.ReadFile(cfgPath)
	if string(cfgRepaired) != string(cfgBefore) {
		t.Fatal("force repair changed existing runtime config")
	}

	// Remove guarded by modified tree unless force.
	requireNoError(t, os.WriteFile(filepath.Join(assetPath, "model.bin"), []byte("tampered-again"), 0o644), "tamper asset again")
	if _, err := RemoveAssets(ctx, mgr, AssetRemoveRequest{Engine: "custom", Assets: []string{"voice-small"}}); err == nil {
		t.Fatal("remove of modified asset succeeded without force")
	} else {
		assertExitCode(t, err, configedit.ExitConflict)
	}
	if !pathExists(assetPath) || !pathExists(AssetLedgerPath(e.paths, "custom")) {
		t.Fatal("conflict removed modified tree or ledger")
	}
	if _, err := RemoveAssets(ctx, mgr, AssetRemoveRequest{Engine: "custom", Assets: []string{"voice-small"}, Force: true}); err != nil {
		t.Fatalf("force remove modified asset: %v", err)
	}
	if pathExists(assetPath) || pathExists(AssetLedgerPath(e.paths, "custom")) {
		t.Fatal("force remove left asset state")
	}

	// Unmanaged destination is never overwritten or removed, even with force.
	requireNoError(t, os.MkdirAll(assetPath, 0o700), "mkdir unmanaged")
	requireNoError(t, os.WriteFile(filepath.Join(assetPath, "keep.txt"), []byte("user data"), 0o600), "write unmanaged")
	if _, err := InstallAssets(ctx, mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"voice-small"}, Force: true}); err == nil {
		t.Fatal("install overwrote unmanaged destination")
	} else {
		assertExitCode(t, err, configedit.ExitConflict)
	}
	if got, _ := os.ReadFile(filepath.Join(assetPath, "keep.txt")); string(got) != "user data" {
		t.Fatal("unmanaged destination was modified")
	}
	if _, err := RemoveAssets(ctx, mgr, AssetRemoveRequest{Engine: "custom", Assets: []string{"voice-small"}, Force: true}); err == nil {
		t.Fatal("remove touched unmanaged destination")
	}
	if err := PurgeAssets(ctx, mgr, "custom", true); err != nil {
		t.Fatalf("purge without ledger: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(assetPath, "keep.txt")); string(got) != "user data" {
		t.Fatal("purge removed unmanaged destination")
	}
}

func TestAssetUpdateLifecycleAndCatalogRemoval(t *testing.T) {
	e, mgr, bundle, dir := genericWorldWith(t, []genericAssetSpec{{id: "voice-small", version: "1.0.0", content: "model-v1"}})
	ctx := t.Context()
	cfgPath := e.paths.EngineConfigPath("custom")
	assetPath := filepath.Join(e.paths.EngineDataDir("custom"), "voice-small")
	if _, err := InstallAssets(ctx, mgr, AssetInstallRequest{
		Engine: "custom", Assets: []string{"voice-small"},
		InstallOptions: map[string]string{"model_tag": "large", "enable": "true"},
	}); err != nil {
		t.Fatalf("install asset: %v", err)
	}
	cfgBefore, err := os.ReadFile(cfgPath)
	requireNoError(t, err, "read config")
	if !strings.Contains(string(cfgBefore), `custom_model = "large"`) {
		t.Fatalf("config not seeded: %q", cfgBefore)
	}

	index2, _ := genericCatalogWithAssets(t, e, bundle, dir, []genericAssetSpec{
		{id: "voice-small", version: "2.0.0", content: "model-v2"},
	})
	mgr2 := catalogMgr(e, index2, func(o *Options) { o.Host = genericTestHost() })

	check, err := UpdateAssets(ctx, mgr2, AssetUpdateRequest{Engine: "custom", All: true, Check: true})
	requireNoError(t, err, "check asset update")
	if !check.DryRun || check.Changed || len(check.Assets) != 1 || check.Assets[0].Action != "update" {
		t.Fatalf("update check = %+v", check)
	}
	if got, _ := os.ReadFile(filepath.Join(assetPath, "model.bin")); string(got) != "model-v1" {
		t.Fatal("update check modified asset tree")
	}
	if _, err := UpdateAssets(ctx, mgr2, AssetUpdateRequest{Engine: "custom", All: true}); err == nil {
		t.Fatal("non-interactive update without --yes succeeded")
	} else {
		assertExitCode(t, err, configedit.ExitUsage)
	}
	upd, err := UpdateAssets(ctx, mgr2, AssetUpdateRequest{Engine: "custom", All: true, Yes: true})
	requireNoError(t, err, "update assets")
	if !upd.Changed || len(upd.Assets) != 1 || upd.Assets[0].Action != "update" || len(upd.Assets[0].Seeds) != 0 {
		t.Fatalf("update result = %+v", upd)
	}
	if got, _ := os.ReadFile(filepath.Join(assetPath, "model.bin")); string(got) != "model-v2" {
		t.Fatalf("updated tree = %q", got)
	}
	ledger, err := LoadAssetLedger(e.paths, "custom")
	requireNoError(t, err, "load ledger after update")
	seededAfterUpdate := ledger.Assets["voice-small"].Seeded
	if ledger.Assets["voice-small"].AssetVersion != "2.0.0" || len(seededAfterUpdate) != 3 ||
		seededAfterUpdate[0].RuntimeKey != "custom_model" || seededAfterUpdate[0].Value != "large" ||
		seededAfterUpdate[1].RuntimeKey != "custom_enabled" || seededAfterUpdate[1].Value != true ||
		seededAfterUpdate[2].RuntimeKey != "data_path" || seededAfterUpdate[2].Value != filepath.Join(e.paths.EngineDataDir("custom")) {
		t.Fatalf("ledger after update = %+v", ledger.Assets["voice-small"])
	}
	cfgAfter, err := os.ReadFile(cfgPath)
	requireNoError(t, err, "read config after update")
	if string(cfgAfter) != string(cfgBefore) {
		t.Fatalf("asset update modified runtime config: %q", cfgAfter)
	}

	// Catalog drops the asset: update keeps it with a warning and never edits
	// runtime config.
	index3, _ := genericCatalogWithAssets(t, e, bundle, dir, []genericAssetSpec{
		{id: "voice-other", version: "1.0.0", content: "other-v1"},
	})
	mgr3 := catalogMgr(e, index3, func(o *Options) { o.Host = genericTestHost() })
	kept, err := UpdateAssets(ctx, mgr3, AssetUpdateRequest{Engine: "custom", All: true, Yes: true})
	requireNoError(t, err, "update with removed catalog asset")
	if kept.Changed || !strings.Contains(strings.Join(kept.Warnings, "\n"), "not in the current catalog") {
		t.Fatalf("catalog-removed update = %+v", kept)
	}
	if !pathExists(assetPath) || !pathExists(filepath.Join(assetPath, "model.bin")) {
		t.Fatal("catalog-removed asset tree was removed")
	}
	ledger, _ = LoadAssetLedger(e.paths, "custom")
	if ledger.Assets["voice-small"] == nil {
		t.Fatal("catalog-removed asset ledger entry was removed")
	}
	cfgAfter, _ = os.ReadFile(cfgPath)
	if string(cfgAfter) != string(cfgBefore) {
		t.Fatal("catalog-removed update edited runtime config")
	}
}

func TestAssetGraphRequiresConflictsReplacesAndCascade(t *testing.T) {
	t.Run("requires and cascade removal", func(t *testing.T) {
		e, mgr, _, _ := genericWorldWith(t, []genericAssetSpec{
			{id: "base", version: "1.0.0", content: "base"},
			{id: "child-a", version: "1.0.0", content: "child-a", mutate: func(d *CatalogAssetDescriptor) { d.Requires = []string{"base"} }},
			{id: "child-b", version: "1.0.0", content: "child-b", mutate: func(d *CatalogAssetDescriptor) { d.Requires = []string{"base"} }},
		})
		ctx := t.Context()
		if _, err := InstallAssets(ctx, mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"child-a"}}); err == nil {
			t.Fatal("install of asset with missing dependency succeeded")
		} else {
			assertExitCode(t, err, configedit.ExitValidation)
		}
		if _, err := InstallAssets(ctx, mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"base", "child-a", "child-b"}}); err != nil {
			t.Fatalf("install graph: %v", err)
		}
		ledger, _ := LoadAssetLedger(e.paths, "custom")
		if len(ledger.Assets) != 3 {
			t.Fatalf("installed graph = %+v", ledger.Assets)
		}
		// Removing a shared dependency requires cascade; removing a leaf does
		// not remove the shared dependency or sibling.
		if _, err := RemoveAssets(ctx, mgr, AssetRemoveRequest{Engine: "custom", Assets: []string{"base"}}); err == nil {
			t.Fatal("remove of required dependency succeeded without cascade")
		} else {
			assertExitCode(t, err, configedit.ExitValidation)
		}
		if _, err := RemoveAssets(ctx, mgr, AssetRemoveRequest{Engine: "custom", Assets: []string{"child-a"}, Force: true}); err != nil {
			t.Fatalf("remove leaf: %v", err)
		}
		ledger, _ = LoadAssetLedger(e.paths, "custom")
		if ledger.Assets["base"] == nil || ledger.Assets["child-b"] == nil || ledger.Assets["child-a"] != nil {
			t.Fatalf("after leaf removal = %+v", ledger.Assets)
		}
		if _, err := RemoveAssets(ctx, mgr, AssetRemoveRequest{Engine: "custom", Assets: []string{"base"}, Cascade: true, Force: true}); err != nil {
			t.Fatalf("cascade remove dependency: %v", err)
		}
		if pathExists(AssetLedgerPath(e.paths, "custom")) || pathExists(filepath.Join(e.paths.EngineDataDir("custom"), "base")) ||
			pathExists(filepath.Join(e.paths.EngineDataDir("custom"), "child-b")) {
			t.Fatal("cascade removal left managed assets")
		}
	})

	t.Run("conflicts both sides", func(t *testing.T) {
		e, mgr, _, _ := genericWorldWith(t, []genericAssetSpec{
			{id: "alpha", version: "1.0.0", content: "alpha", mutate: func(d *CatalogAssetDescriptor) { d.Conflicts = []string{"beta"} }},
			{id: "beta", version: "1.0.0", content: "beta", mutate: func(d *CatalogAssetDescriptor) { d.Conflicts = []string{"alpha"} }},
		})
		ctx := t.Context()
		if _, err := InstallAssets(ctx, mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"alpha", "beta"}}); err == nil {
			t.Fatal("conflicting selection succeeded")
		} else {
			assertExitCode(t, err, configedit.ExitValidation)
		}
		if _, err := InstallAssets(ctx, mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"alpha"}}); err != nil {
			t.Fatalf("install alpha: %v", err)
		}
		if _, err := InstallAssets(ctx, mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"beta"}}); err == nil {
			t.Fatal("installed conflict was not enforced at install")
		} else {
			assertExitCode(t, err, configedit.ExitValidation)
		}
		if _, err := RemoveAssets(ctx, mgr, AssetRemoveRequest{Engine: "custom", Assets: []string{"alpha"}, Force: true}); err != nil {
			t.Fatalf("remove alpha: %v", err)
		}
		if _, err := InstallAssets(ctx, mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"beta"}}); err != nil {
			t.Fatalf("install beta: %v", err)
		}
		if _, err := InstallAssets(ctx, mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"alpha"}}); err == nil {
			t.Fatal("reverse conflict side was not enforced")
		} else {
			assertExitCode(t, err, configedit.ExitValidation)
		}
		_ = e
	})

	t.Run("replaces and dependent protection", func(t *testing.T) {
		e, mgr, _, _ := genericWorldWith(t, []genericAssetSpec{
			{id: "old", version: "1.0.0", content: "old"},
			{id: "new", version: "1.0.0", content: "new", mutate: func(d *CatalogAssetDescriptor) { d.Replaces = []string{"old"} }},
			{id: "consumer", version: "1.0.0", content: "consumer", mutate: func(d *CatalogAssetDescriptor) { d.Requires = []string{"old"} }},
		})
		ctx := t.Context()
		if _, err := InstallAssets(ctx, mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"old", "consumer"}}); err != nil {
			t.Fatalf("install old and consumer: %v", err)
		}
		if _, err := InstallAssets(ctx, mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"new"}}); err == nil {
			t.Fatal("replacement broke an installed dependent")
		} else {
			assertExitCode(t, err, configedit.ExitValidation)
		}
		if _, err := RemoveAssets(ctx, mgr, AssetRemoveRequest{Engine: "custom", Assets: []string{"consumer"}, Force: true}); err != nil {
			t.Fatalf("remove consumer: %v", err)
		}
		res, err := InstallAssets(ctx, mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"new"}})
		requireNoError(t, err, "install replacement")
		if !res.Changed {
			t.Fatalf("replacement result = %+v", res)
		}
		ledger, _ := LoadAssetLedger(e.paths, "custom")
		if ledger.Assets["old"] != nil || ledger.Assets["new"] == nil {
			t.Fatalf("ledger after replacement = %+v", ledger.Assets)
		}
		if pathExists(filepath.Join(e.paths.EngineDataDir("custom"), "old")) || !pathExists(filepath.Join(e.paths.EngineDataDir("custom"), "new")) {
			t.Fatal("replacement tree state mismatch")
		}
	})
}

func TestAssetPurgeModifiedSeedsAndUnmanagedGuards(t *testing.T) {
	t.Run("modified requires force", func(t *testing.T) {
		e, mgr, _, _ := genericWorldWith(t, []genericAssetSpec{{id: "voice-small", version: "1.0.0", content: "model-v1"}})
		ctx := t.Context()
		if _, err := InstallAssets(ctx, mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"voice-small"}}); err != nil {
			t.Fatalf("install asset: %v", err)
		}
		assetPath := filepath.Join(e.paths.EngineDataDir("custom"), "voice-small")
		requireNoError(t, os.WriteFile(filepath.Join(assetPath, "model.bin"), []byte("tampered"), 0o644), "tamper asset")
		cfgBefore, _ := os.ReadFile(e.paths.EngineConfigPath("custom"))
		if _, err := mgr.Remove(ctx, RemoveRequest{Name: "custom", Purge: true}); err == nil {
			t.Fatal("purge removed modified asset without force")
		} else {
			assertExitCode(t, err, configedit.ExitConflict)
		}
		if !pathExists(assetPath) || !pathExists(e.ledgerPath("custom")) || !pathExists(e.symlink("custom")) {
			t.Fatal("failed purge changed plugin or asset state")
		}
		preview, err := mgr.Remove(ctx, RemoveRequest{Name: "custom", Purge: true, Force: true, DryRun: true})
		requireNoError(t, err, "dry-run forced purge")
		if preview.DryRun == false || len(preview.Plan.Assets) != 1 || preview.Plan.Assets[0].Action != "remove" {
			t.Fatalf("dry-run purge plan = %+v", preview.Plan)
		}
		if !pathExists(assetPath) {
			t.Fatal("dry-run purge removed asset")
		}
		if _, err := mgr.Remove(ctx, RemoveRequest{Name: "custom", Purge: true, Force: true}); err != nil {
			t.Fatalf("forced purge: %v", err)
		}
		if pathExists(assetPath) || pathExists(AssetLedgerPath(e.paths, "custom")) {
			t.Fatal("forced purge left asset state")
		}
		cfgAfter, _ := os.ReadFile(e.paths.EngineConfigPath("custom"))
		if string(cfgAfter) != string(cfgBefore) {
			t.Fatal("purge edited runtime config")
		}
	})

	t.Run("seeded value pointing into tree requires force", func(t *testing.T) {
		e, mgr, _, _ := genericWorldWith(t, []genericAssetSpec{{id: "voice-small", version: "1.0.0", content: "model-v1"}})
		ctx := t.Context()
		if _, err := InstallAssets(ctx, mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"voice-small"}}); err != nil {
			t.Fatalf("install asset: %v", err)
		}
		assetPath := filepath.Join(e.paths.EngineDataDir("custom"), "voice-small")
		ledger, err := LoadAssetLedger(e.paths, "custom")
		requireNoError(t, err, "load ledger")
		entry := ledger.Assets["voice-small"]
		entry.Seeded = append(entry.Seeded, AssetSeedRecord{
			RuntimeKey: "custom_model", Value: assetPath,
		})
		requireNoError(t, os.Remove(filepath.Join(assetPath, ".voicego-asset.json")), "remove asset marker")
		requireNoError(t, writeAssetMarker(assetPath, "custom", entry), "update asset marker seed")
		requireNoError(t, SaveAssetLedger(e.paths, ledger), "update ledger seed")
		cfgBefore, _ := os.ReadFile(e.paths.EngineConfigPath("custom"))
		if _, err := mgr.Remove(ctx, RemoveRequest{Name: "custom", Purge: true}); err == nil {
			t.Fatal("purge removed asset referenced by seeded value without force")
		} else {
			assertExitCode(t, err, configedit.ExitConflict)
			if !strings.Contains(err.Error(), "runtime config was not changed") {
				t.Fatalf("seed purge error = %v", err)
			}
		}
		if !pathExists(assetPath) {
			t.Fatal("guarded purge removed asset")
		}
		res, err := mgr.Remove(ctx, RemoveRequest{Name: "custom", Purge: true, Force: true})
		requireNoError(t, err, "forced seeded purge")
		if !strings.Contains(strings.Join(res.Warnings, "\n"), "runtime key still points into") {
			t.Fatalf("seed purge warnings = %v", res.Warnings)
		}
		cfgAfter, _ := os.ReadFile(e.paths.EngineConfigPath("custom"))
		if string(cfgAfter) != string(cfgBefore) {
			t.Fatal("seeded purge edited runtime config")
		}
	})
}

func TestAssetUpdatePreservesSeededGuardForRemoveAndPurge(t *testing.T) {
	e, mgr, bundle, dir := genericWorldWith(t, []genericAssetSpec{{id: "voice-small", version: "1.0.0", content: "model-v1"}})
	ctx := t.Context()
	cfgPath := e.paths.EngineConfigPath("custom")
	assetPath := filepath.Join(e.paths.EngineDataDir("custom"), "voice-small")
	if _, err := InstallAssets(ctx, mgr, AssetInstallRequest{
		Engine: "custom", Assets: []string{"voice-small"},
	}); err != nil {
		t.Fatalf("install asset: %v", err)
	}
	// Record a seeded runtime value pointing into the installed tree, then
	// update the asset; provenance must survive so remove/purge still guards.
	ledger, err := LoadAssetLedger(e.paths, "custom")
	requireNoError(t, err, "load ledger")
	entry := ledger.Assets["voice-small"]
	entry.Seeded = append(entry.Seeded, AssetSeedRecord{RuntimeKey: "custom_model", Value: assetPath})
	requireNoError(t, os.Remove(filepath.Join(assetPath, ".voicego-asset.json")), "remove marker")
	requireNoError(t, writeAssetMarker(assetPath, "custom", entry), "write marker")
	requireNoError(t, SaveAssetLedger(e.paths, ledger), "save ledger")
	cfgBefore, err := os.ReadFile(cfgPath)
	requireNoError(t, err, "read config")
	index2, _ := genericCatalogWithAssets(t, e, bundle, dir, []genericAssetSpec{
		{id: "voice-small", version: "2.0.0", content: "model-v2"},
	})
	mgr2 := catalogMgr(e, index2, func(o *Options) { o.Host = genericTestHost() })
	if _, err := UpdateAssets(ctx, mgr2, AssetUpdateRequest{Engine: "custom", All: true, Yes: true}); err != nil {
		t.Fatalf("update assets: %v", err)
	}
	updated, err := LoadAssetLedger(e.paths, "custom")
	requireNoError(t, err, "load updated ledger")
	foundSeed := false
	for _, s := range updated.Assets["voice-small"].Seeded {
		if s.RuntimeKey == "custom_model" && s.Value == assetPath {
			foundSeed = true
		}
	}
	if !foundSeed {
		t.Fatalf("update dropped seeded provenance: %+v", updated.Assets["voice-small"].Seeded)
	}
	if _, err := RemoveAssets(ctx, mgr2, AssetRemoveRequest{Engine: "custom", Assets: []string{"voice-small"}}); err == nil {
		t.Fatal("asset remove ignored seeded value preserved by update")
	} else {
		assertExitCode(t, err, configedit.ExitConflict)
	}
	if _, err := mgr2.Remove(ctx, RemoveRequest{Name: "custom", Purge: true}); err == nil {
		t.Fatal("purge ignored seeded value preserved by update")
	} else {
		assertExitCode(t, err, configedit.ExitConflict)
	}
	if !pathExists(assetPath) || !pathExists(e.symlink("custom")) {
		t.Fatal("guarded remove/purge changed installed state")
	}
	if _, err := mgr2.Remove(ctx, RemoveRequest{Name: "custom", Purge: true, Force: true}); err != nil {
		t.Fatalf("forced purge: %v", err)
	}
	cfgAfter, err := os.ReadFile(cfgPath)
	requireNoError(t, err, "read config after forced purge")
	if string(cfgAfter) != string(cfgBefore) {
		t.Fatal("seeded guard force purge edited runtime config")
	}
}

func TestSchema1InstallIgnoresV2CatalogAssetDescriptors(t *testing.T) {
	e := newTestEnv(t)
	bundle, _ := e.bundle(bundleSpec{
		Engine: "custom", Version: "1.0.0", Sign: true,
		Template: "voice = \"en\"\n",
	})
	dir := filepath.Join(e.parent, "assets")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir assets: %v", err)
	}
	archive := writeGenericAssetArchive(t, dir, "voice-small", "1.0.0", "model-v1")
	base := serveFixtureAssets(t, dir)
	desc := genericAssetDescriptor(t, "voice-small", "1.0.0", archive, base+"/"+filepath.Base(archive), func(d *CatalogAssetDescriptor) {
		d.Recommended = true
	})
	cat := buildCatalogFixture(t, catalogPluginSpec{
		Key: "custom", PublisherKey: e.pubB64, SourceRepo: "https://example.test/repo",
		Versions: map[string]string{"1.0.0": bundle}, Assets: []CatalogAssetDescriptor{desc},
	})
	index, _, _ := e.catalog(cat, true)
	mgr := catalogMgr(e, index, func(o *Options) { o.Host = genericTestHost() })
	ctx := t.Context()
	res, err := mgr.Install(ctx, InstallRequest{Name: "custom", Version: "1.0.0"})
	requireNoError(t, err, "schema-1 install with v2 catalog")
	if len(res.Assets) != 0 {
		t.Fatalf("schema-1 install picked catalog assets: %+v", res.Assets)
	}
	assetPath := filepath.Join(e.paths.EngineDataDir("custom"), "voice-small")
	if pathExists(assetPath) || pathExists(AssetLedgerPath(e.paths, "custom")) {
		t.Fatal("schema-1 install created asset state")
	}
	list, err := ListAssets(ctx, mgr, AssetListRequest{Engine: "custom"})
	requireNoError(t, err, "schema-1 asset list")
	if len(list.Assets) != 0 {
		t.Fatalf("schema-1 asset list = %+v", list.Assets)
	}
	ver, err := VerifyAssets(ctx, mgr, AssetVerifyRequest{Engine: "custom"})
	requireNoError(t, err, "schema-1 asset verify")
	if !ver.OK || len(ver.Assets) != 0 {
		t.Fatalf("schema-1 verify = %+v", ver)
	}
}

func TestSchema2CatalogFiltersMultiVersionAndNewerHostDescriptors(t *testing.T) {
	e := newTestEnv(t)
	bundle1, _ := e.bundle(bundleSpec{
		Engine: "custom", Version: "1.0.0", Sign: true,
		Template: "voice = \"en\"\n", Schema: genericSchema(), Assets: genericAssetsManifest(), Runtime: genericRuntime(),
	})
	bundle2, _ := e.bundle(bundleSpec{
		Engine: "custom", Version: "2.0.0", Sign: true,
		Template: "voice = \"en\"\n", Schema: genericSchema(), Assets: genericAssetsManifest(), Runtime: genericRuntime(),
	})
	dir := filepath.Join(e.parent, "assets")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir assets: %v", err)
	}
	base := serveFixtureAssets(t, dir)
	desc1 := genericAssetDescriptor(t, "voice-small", "1.0.0", writeGenericAssetArchive(t, dir, "voice-small", "1.0.0", "model-v1"),
		base+"/voice-small-1.0.0.tar.gz", func(d *CatalogAssetDescriptor) { d.RequiresPlugin = ">=1.0.0 <2.0.0" })
	desc2 := genericAssetDescriptor(t, "voice-small", "2.0.0", writeGenericAssetArchive(t, dir, "voice-small", "2.0.0", "model-v2"),
		base+"/voice-small-2.0.0.tar.gz", func(d *CatalogAssetDescriptor) {
			d.RequiresPlugin = ">=2.0.0 <3.0.0"
			d.Recommended = true
		})
	futureHost := genericAssetDescriptor(t, "voice-newer-host", "1.0.0", writeGenericAssetArchive(t, dir, "voice-newer-host", "1.0.0", "newer-host"),
		base+"/voice-newer-host-1.0.0.tar.gz", func(d *CatalogAssetDescriptor) {
			d.RequiresPlugin = ">=1.0.0 <2.0.0"
			d.MinVoicego = "9.0.0"
		})
	cat := buildCatalogFixture(t, catalogPluginSpec{
		Key: "custom", PublisherKey: e.pubB64, SourceRepo: "https://example.test/repo",
		Versions: map[string]string{"1.0.0": bundle1, "2.0.0": bundle2},
		Assets:   []CatalogAssetDescriptor{desc1, desc2, futureHost},
	})
	index, _, _ := e.catalog(cat, true)
	mgr := catalogMgr(e, index, func(o *Options) { o.Host = genericTestHost() })
	ctx := t.Context()
	installed, err := mgr.Install(ctx, InstallRequest{Name: "custom", Version: "1.0.0"})
	requireNoError(t, err, "install engine with v2 catalog")
	if len(installed.Assets) != 0 {
		t.Fatalf("install picked recommended descriptors for other versions: %+v", installed.Assets)
	}
	list, err := ListAssets(ctx, mgr, AssetListRequest{Engine: "custom"})
	requireNoError(t, err, "filtered asset list")
	if len(list.Assets) != 1 || list.Assets[0].ID != "voice-small" || list.Assets[0].AssetVersion != "1.0.0" {
		t.Fatalf("filtered asset list = %+v", list.Assets)
	}
	res, err := InstallAssets(ctx, mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"voice-small"}})
	requireNoError(t, err, "install applicable descriptor")
	if len(res.Assets) != 1 || res.Assets[0].AssetVersion != "1.0.0" || res.Assets[0].Action != "install" {
		t.Fatalf("installed = %+v", res.Assets)
	}
	got, err := os.ReadFile(filepath.Join(e.paths.EngineDataDir("custom"), "voice-small", "model.bin"))
	requireNoError(t, err, "read installed model")
	if string(got) != "model-v1" {
		t.Fatalf("installed descriptor version content = %q", got)
	}
}

func TestAssetCommandsRespectSettingsOwnership(t *testing.T) {
	e, mgr, _, _ := genericWorldWith(t, []genericAssetSpec{{id: "voice-small", version: "1.0.0", content: "model-v1"}})
	ctx := t.Context()
	cfgPath := e.paths.EngineConfigPath("custom")
	if err := os.Remove(cfgPath); err != nil && !os.IsNotExist(err) {
		t.Fatalf("remove config: %v", err)
	}
	snapshot := func() map[string][]byte {
		out := map[string][]byte{}
		for _, p := range []string{e.rootPath, e.outPath, e.alphaPath} {
			b, err := os.ReadFile(p)
			requireNoError(t, err, "read owned file "+p)
			out[p] = b
		}
		return out
	}
	before := snapshot()

	// Install with seeds creates only the engine's own runtime config file.
	if _, err := InstallAssets(ctx, mgr, AssetInstallRequest{
		Engine: "custom", Assets: []string{"voice-small"},
		InstallOptions: map[string]string{"model_tag": "large", "enable": "true"},
	}); err != nil {
		t.Fatalf("install asset: %v", err)
	}
	after := snapshot()
	for p, want := range before {
		if string(after[p]) != string(want) {
			t.Fatalf("asset install modified core runtime config %s", p)
		}
	}
	if pathExists(e.paths.CTLJournal()) {
		t.Fatal("asset install wrote the ctl journal")
	}
	// The only runtime config change is the seeded engine file.
	if got, _ := os.ReadFile(cfgPath); !strings.Contains(string(got), `custom_model = "large"`) {
		t.Fatalf("custom config not seeded: %q", got)
	}

	// User edits the engine config; later asset lifecycle must preserve it
	// byte-for-byte and never write core config or ctl state.
	userConfig := []byte("# user edited\nvoice = \"de\"\ncustom_model = \"manual\"\ncustom_enabled = false\n")
	writeTestFile(t, cfgPath, userConfig, 0o600)
	before = snapshot()
	if _, err := VerifyAssets(ctx, mgr, AssetVerifyRequest{Engine: "custom"}); err != nil {
		t.Fatalf("verify: %v", err)
	}
	if _, err := UpdateAssets(ctx, mgr, AssetUpdateRequest{Engine: "custom", All: true, Yes: true}); err != nil {
		t.Fatalf("update: %v", err)
	}
	if _, err := InstallAssets(ctx, mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"voice-small"}, Force: true}); err != nil {
		t.Fatalf("reinstall: %v", err)
	}
	if _, err := RemoveAssets(ctx, mgr, AssetRemoveRequest{Engine: "custom", Assets: []string{"voice-small"}, Force: true}); err != nil {
		t.Fatalf("remove asset: %v", err)
	}
	if _, err := mgr.Remove(ctx, RemoveRequest{Name: "custom", Purge: true}); err != nil {
		t.Fatalf("remove plugin purge: %v", err)
	}
	after = snapshot()
	for p, want := range before {
		if string(after[p]) != string(want) {
			t.Fatalf("asset lifecycle modified core runtime config %s", p)
		}
	}
	if got, _ := os.ReadFile(cfgPath); string(got) != string(userConfig) {
		t.Fatalf("asset lifecycle modified engine config: %q", got)
	}
	if pathExists(e.paths.CTLJournal()) {
		t.Fatal("asset lifecycle left a ctl journal")
	}
}

func TestAssetOfflineCacheTamperAndUnsignedRefusal(t *testing.T) {
	t.Run("cached artifact offline and tampered", func(t *testing.T) {
		e := newTestEnv(t)
		bundle, _ := e.bundle(bundleSpec{
			Engine: "custom", Version: "1.0.0", Sign: true,
			Template: "voice = \"en\"\n", Schema: genericSchema(), Assets: genericAssetsManifest(), Runtime: genericRuntime(),
		})
		dir := filepath.Join(e.parent, "assets")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir assets: %v", err)
		}
		archive := writeGenericAssetArchive(t, dir, "voice-small", "1.0.0", "model-v1")
		data, err := os.ReadFile(archive)
		requireNoError(t, err, "read archive")
		sha := sha256HexBytes(data)
		url := serveFixtureAssets(t, dir) + "/" + filepath.Base(archive)
		desc := genericAssetDescriptor(t, "voice-small", "1.0.0", archive, url, nil)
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
		// Populate the content-addressed cache exactly as a prior download would
		// and tamper the served source: only the verified cached bytes can be
		// installed.
		cacheDir := e.paths.DownloadsDir()
		if err := os.MkdirAll(cacheDir, 0o700); err != nil {
			t.Fatalf("mkdir cache: %v", err)
		}
		cachePath := filepath.Join(cacheDir, sha)
		requireNoError(t, os.WriteFile(cachePath, data, 0o600), "seed cache")
		requireNoError(t, os.WriteFile(archive, []byte("tampered archive bytes"), 0o600), "tamper served archive")
		res, err := InstallAssets(ctx, mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"voice-small"}})
		requireNoError(t, err, "install from verified cache over tampered source")
		if !res.Changed || len(res.Assets) != 1 || res.Assets[0].Action != "install" {
			t.Fatalf("cache install = %+v", res)
		}
		assetPath := filepath.Join(e.paths.EngineDataDir("custom"), "voice-small")
		if _, err := RemoveAssets(ctx, mgr, AssetRemoveRequest{Engine: "custom", Assets: []string{"voice-small"}, Force: true}); err != nil {
			t.Fatalf("remove cached asset: %v", err)
		}
		// Corrupt cache: offline install must fail closed and leave no state.
		requireNoError(t, os.WriteFile(cachePath, []byte("corrupt"), 0o600), "corrupt cache")
		if _, err := InstallAssets(ctx, mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"voice-small"}, Offline: true}); err == nil {
			t.Fatal("offline install used corrupt cached artifact")
		} else {
			assertExitCode(t, err, configedit.ExitOperational)
		}
		if pathExists(assetPath) || pathExists(AssetLedgerPath(e.paths, "custom")) {
			t.Fatal("failed offline install left asset state")
		}

		// Tampered source archive with no cache fails SHA/size verification.
		requireNoError(t, os.Remove(cachePath), "remove corrupt cache")
		if _, err := InstallAssets(ctx, mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"voice-small"}}); err == nil {
			t.Fatal("install accepted tampered source archive")
		} else {
			assertExitCode(t, err, configedit.ExitValidation)
		}
		if pathExists(assetPath) || pathExists(AssetLedgerPath(e.paths, "custom")) {
			t.Fatal("tampered archive install left asset state")
		}
	})

	t.Run("unsigned catalog cannot supply assets", func(t *testing.T) {
		e := newTestEnv(t)
		bundle, _ := e.bundle(bundleSpec{
			Engine: "custom", Version: "1.0.0", Sign: true,
			Template: "voice = \"en\"\n", Schema: genericSchema(), Assets: genericAssetsManifest(), Runtime: genericRuntime(),
		})
		dir := filepath.Join(e.parent, "assets")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir assets: %v", err)
		}
		archive := writeGenericAssetArchive(t, dir, "voice-small", "1.0.0", "model-v1")
		url := serveFixtureAssets(t, dir) + "/" + filepath.Base(archive)
		desc := genericAssetDescriptor(t, "voice-small", "1.0.0", archive, url, nil)
		cat := buildCatalogFixture(t, catalogPluginSpec{
			Key: "custom", PublisherKey: e.pubB64, SourceRepo: "https://example.test/repo",
			Versions: map[string]string{"1.0.0": bundle}, Assets: []CatalogAssetDescriptor{desc},
		})
		index, _, _ := e.catalog(cat, false)
		mgr := catalogMgr(e, index, func(o *Options) {
			o.Host = genericTestHost()
			o.AllowUnsigned = true
		})
		ctx := t.Context()
		if _, err := mgr.Install(ctx, InstallRequest{Name: "custom", Version: "1.0.0", NoAssets: true, AllowUnsigned: true}); err != nil {
			t.Fatalf("install engine from unsigned catalog: %v", err)
		}
		if _, err := InstallAssets(ctx, mgr, AssetInstallRequest{
			Engine: "custom", Assets: []string{"voice-small"}, AllowUnsigned: true,
		}); err == nil {
			t.Fatal("asset install from unsigned catalog succeeded")
		} else if !IsCode(err, configedit.ExitValidation) || !strings.Contains(err.Error(), "unsigned or unverified catalog") {
			t.Fatalf("unsigned catalog error = %v", err)
		}
		if pathExists(AssetLedgerPath(e.paths, "custom")) {
			t.Fatal("unsigned catalog asset install wrote ledger")
		}
	})
}
