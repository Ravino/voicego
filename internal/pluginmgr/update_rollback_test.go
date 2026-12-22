package pluginmgr

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	enginehost "voicego/internal/plugin"
)

func signedCatalogIndex(t *testing.T, e *testEnv, engine string, versions map[string]string) string {
	t.Helper()
	cat := buildCatalogFixture(t, catalogPluginSpec{
		Key:          engine,
		PublisherKey: e.pubB64,
		SourceRepo:   "https://example.test/repo",
		Versions:     versions,
	})
	idx, _, _ := e.catalog(cat, true)
	return idx
}

func catalogMgr(e *testEnv, index string, adjust ...func(*Options)) *Manager {
	opts := []func(*Options){func(o *Options) { o.CatalogURL = index }}
	opts = append(opts, adjust...)
	return e.manager(opts...)
}

// installCatalogVersion installs a single version of engine from a signed
// catalog. Bundles must already exist in bundles.
func installCatalogVersion(t *testing.T, e *testEnv, engine, version string, bundles map[string]string, adjust ...func(*Options)) *OperationResult {
	t.Helper()
	idx := signedCatalogIndex(t, e, engine, map[string]string{version: bundles[version]})
	mgr := catalogMgr(e, idx, adjust...)
	res, err := mgr.Install(t.Context(), InstallRequest{Name: engine})
	requireNoError(t, err, "install "+engine+" "+version)
	return res
}

func TestUpdateUpToDateAndCheck(t *testing.T) {
	e := newTestEnv(t)
	v1, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
	v2, _ := e.bundle(bundleSpec{Engine: "beta", Version: "2.0.0", Sign: true})
	bundles := map[string]string{"1.0.0": v1, "2.0.0": v2}
	installCatalogVersion(t, e, "beta", "1.0.0", bundles)

	// Catalog whose newest compatible equals installed -> up-to-date, no changes.
	idxOld := signedCatalogIndex(t, e, "beta", map[string]string{"1.0.0": v1})
	mgrOld := catalogMgr(e, idxOld)
	res, err := mgrOld.Update(t.Context(), UpdateRequest{Name: "beta"})
	requireNoError(t, err, "update up-to-date")
	if res.Action != "up-to-date" || res.Changed || res.Version != "1.0.0" || res.Available {
		t.Fatalf("up-to-date result = %+v", res)
	}
	if res.Reload == nil || !res.Reload.Skipped || res.Reload.Reason != "nothing changed" {
		t.Fatalf("reload = %+v", res.Reload)
	}

	// Install 2.0.0 through the catalog that has both versions.
	idxBoth := signedCatalogIndex(t, e, "beta", bundles)
	mgrUpd := catalogMgr(e, idxBoth)
	res, err = mgrUpd.Update(t.Context(), UpdateRequest{Name: "beta"})
	requireNoError(t, err, "update to 2.0.0")
	if res.Action != "updated" || res.Version != "2.0.0" || res.PreviousVersion != "1.0.0" {
		t.Fatalf("update result = %+v", res)
	}
	res, err = mgrOld.Update(t.Context(), UpdateRequest{Name: "beta"})
	requireNoError(t, err, "update with older catalog")
	if res.Action != "up-to-date" || res.Changed || res.Version != "2.0.0" {
		t.Fatalf("older catalog result = %+v", res)
	}
	found := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "is older than installed 2.0.0") {
			found = true
		}
	}
	if !found {
		t.Fatalf("older catalog warnings = %v", res.Warnings)
	}

	// Explicit downgrade through update.
	res, err = mgrOld.Update(t.Context(), UpdateRequest{Name: "beta", Version: "1.0.0"})
	requireNoError(t, err, "explicit downgrade")
	if res.Action != "downgraded" || res.Version != "1.0.0" || res.PreviousVersion != "2.0.0" || !res.Changed {
		t.Fatalf("downgrade result = %+v", res)
	}
	if res.Message != "downgraded beta 2.0.0 -> 1.0.0" {
		t.Fatalf("downgrade message = %q", res.Message)
	}
	if !pathExists(e.versionDir("beta", "2.0.0")) || !pathExists(e.versionDir("beta", "1.0.0")) {
		t.Fatal("update pruned the version needed for rollback")
	}
	ledger, has, err := LoadLedger(e.paths, "beta")
	requireNoError(t, err, "load ledger")
	if !has || ledger.Active != "1.0.0" || ledger.Previous != "2.0.0" {
		t.Fatalf("ledger after downgrade = %+v", ledger)
	}
	if symlinkTarget(t, e.symlink("beta")) != symlinkTargetFor("beta", "1.0.0") {
		t.Fatalf("symlink target = %q", symlinkTarget(t, e.symlink("beta")))
	}
}

func TestUpdateCheckDryRunAndValidation(t *testing.T) {
	e := newTestEnv(t)
	v1, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
	v2, _ := e.bundle(bundleSpec{Engine: "beta", Version: "2.0.0", Sign: true})
	bundles := map[string]string{"1.0.0": v1, "2.0.0": v2}
	installCatalogVersion(t, e, "beta", "1.0.0", bundles)
	idx := signedCatalogIndex(t, e, "beta", bundles)
	mgr := catalogMgr(e, idx)

	// --check reports availability and changes nothing.
	res, err := mgr.Update(t.Context(), UpdateRequest{Name: "beta", Check: true})
	requireNoError(t, err, "update check")
	if res.Action != "update-available" || !res.Available || res.Changed || res.Version != "2.0.0" || res.PreviousVersion != "1.0.0" {
		t.Fatalf("check result = %+v", res)
	}
	if res.Reload == nil || !res.Reload.Skipped || res.Reload.Reason != "--check: no changes applied" {
		t.Fatalf("check reload = %+v", res.Reload)
	}
	if pathExists(e.versionDir("beta", "2.0.0")) {
		t.Fatal("--check wrote a version directory")
	}

	// --dry-run plans without changes.
	res, err = mgr.Update(t.Context(), UpdateRequest{Name: "beta", DryRun: true})
	requireNoError(t, err, "update dry-run")
	if !res.DryRun || res.Changed || res.Version != "2.0.0" || res.Plan == nil {
		t.Fatalf("dry-run result = %+v", res)
	}
	if res.Plan.VersionDir != e.versionDir("beta", "2.0.0") || res.Plan.SymlinkTarget != symlinkTargetFor("beta", "2.0.0") {
		t.Fatalf("dry-run plan = %+v", res.Plan)
	}
	if res.Reload == nil || res.Reload.Reason != "--dry-run: no changes applied" {
		t.Fatalf("dry-run reload = %+v", res.Reload)
	}
	if pathExists(e.versionDir("beta", "2.0.0")) {
		t.Fatal("--dry-run wrote a version directory")
	}

	// Empty name is a usage error.
	_, err = mgr.Update(t.Context(), UpdateRequest{})
	assertExitCode(t, err, 2)

	// Not-installed plugin yields conflict.
	_, err = mgr.Update(t.Context(), UpdateRequest{Name: "missing"})
	assertExitCode(t, err, 5)

	// Installed plugin absent from the catalog yields validation error.
	idxEmpty := signedCatalogIndex(t, e, "gamma", map[string]string{
		"1.0.0": mustBundle(t, e, "gamma", "1.0.0"),
	})
	mgrMissing := catalogMgr(e, idxEmpty)
	_, err = mgrMissing.Update(t.Context(), UpdateRequest{Name: "beta"})
	assertExitCode(t, err, 3)
}

func mustBundle(t *testing.T, e *testEnv, engine, version string) string {
	t.Helper()
	p, _ := e.bundle(bundleSpec{Engine: engine, Version: version, Sign: true})
	return p
}

func TestUpdateSymlinkConfigSchemaAndConformance(t *testing.T) {
	e := newTestEnv(t)
	v1, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
	bundles := map[string]string{"1.0.0": v1}
	installCatalogVersion(t, e, "beta", "1.0.0", bundles)
	cfgPath := e.paths.EngineConfigPath("beta")
	writeTestFile(t, cfgPath, []byte("voice = \"en\"\n"), 0o600)

	// New version whose schema rejects the existing config.
	schema := &enginehost.PluginConfigSchema{
		Schema:         1,
		AdditionalKeys: true,
		Fields: []enginehost.PluginConfigField{{
			Key: "voice", Type: "string", Required: true,
			Enum: json.RawMessage(`["fr"]`),
		}},
	}
	v2Schema, _ := e.bundle(bundleSpec{
		Engine: "beta", Version: "2.0.0", Sign: true,
		Template: "voice = \"fr\"\n", Schema: schema,
	})
	idx := signedCatalogIndex(t, e, "beta", map[string]string{"1.0.0": v1, "2.0.0": v2Schema})
	mgr := catalogMgr(e, idx)
	_, err := mgr.Update(t.Context(), UpdateRequest{Name: "beta"})
	assertExitCode(t, err, 3)
	if pathExists(e.versionDir("beta", "2.0.0")) {
		t.Fatal("schema-rejected update left a version directory")
	}

	// Conformance failure on update leaves installed state unchanged.
	v2Shell, _ := e.bundle(bundleSpec{Engine: "beta", Version: "2.0.0", Sign: true})
	idx2 := signedCatalogIndex(t, e, "beta", map[string]string{"1.0.0": v1, "2.0.0": v2Shell})
	mgrStrict := catalogMgr(e, idx2, func(o *Options) {
		o.NoCheck = false
		o.ConformanceTimeout = 5 * time.Second
	})
	_, err = mgrStrict.Update(t.Context(), UpdateRequest{Name: "beta"})
	assertExitCode(t, err, 4)
	ledger, has, lerr := LoadLedger(e.paths, "beta")
	requireNoError(t, lerr, "load ledger")
	if !has || ledger.Active != "1.0.0" || ledger.Previous != "" {
		t.Fatalf("ledger after failed update = %+v", ledger)
	}
	if pathExists(e.versionDir("beta", "2.0.0")) || dirNonEmpty(t, filepath.Join(e.pluginsRoot(), ".staging")) {
		t.Fatal("failed update left version or staging content")
	}
	if pending, _ := JournalStatus(e.paths); pending {
		t.Fatal("journal left after failed update")
	}

	// Broken symlink blocks update.
	if err := os.Remove(e.symlink("beta")); err != nil {
		t.Fatal(err)
	}
	err = os.Symlink("bogus-target", e.symlink("beta"))
	requireNoError(t, err, "create broken symlink")
	_, err = mgr.Update(t.Context(), UpdateRequest{Name: "beta"})
	assertExitCode(t, err, 5)
	_ = os.Remove(e.symlink("beta"))
	requireNoError(t, os.Symlink(symlinkTargetFor("beta", "1.0.0"), e.symlink("beta")), "restore symlink")
}

func dirNonEmpty(t *testing.T, dir string) bool {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	return len(entries) > 0
}

func TestUpdateReusesExistingVersionAndRejectsCorruptDir(t *testing.T) {
	e := newTestEnv(t)
	v1, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
	v2, _ := e.bundle(bundleSpec{Engine: "beta", Version: "2.0.0", Sign: true})
	bundles := map[string]string{"1.0.0": v1, "2.0.0": v2}
	installCatalogVersion(t, e, "beta", "1.0.0", bundles)
	idx := signedCatalogIndex(t, e, "beta", bundles)
	mgr := catalogMgr(e, idx)
	_, err := mgr.Update(t.Context(), UpdateRequest{Name: "beta"})
	requireNoError(t, err, "update to 2.0.0")
	// Rollback keeps 2.0.0 on disk; updating again reuses the verified directory.
	_, err = mgr.Rollback(t.Context(), RollbackRequest{Name: "beta"})
	requireNoError(t, err, "rollback to 1.0.0")
	stampBefore := fileInfoModTime(t, filepath.Join(e.versionDir("beta", "2.0.0"), "plugin.json"))
	if err := os.Chtimes(filepath.Join(e.versionDir("beta", "2.0.0"), "plugin.json"), time.Unix(1600000000, 0), time.Unix(1600000000, 0)); err != nil {
		t.Fatal(err)
	}
	res, err := mgr.Update(t.Context(), UpdateRequest{Name: "beta"})
	requireNoError(t, err, "reuse update")
	if res.Action != "updated" || res.Version != "2.0.0" {
		t.Fatalf("reuse result = %+v", res)
	}
	_ = stampBefore
	if time.Now().Sub(fileInfoModTime(t, filepath.Join(e.versionDir("beta", "2.0.0"), "plugin.json"))) < time.Hour {
		t.Fatal("existing 2.0.0 directory was rewritten instead of reused")
	}

	// Corrupt an existing target version directory; update must conflict.
	_, err = mgr.Rollback(t.Context(), RollbackRequest{Name: "beta"})
	requireNoError(t, err, "rollback to 1.0.0 before corrupting target")
	if err := os.RemoveAll(e.versionDir("beta", "2.0.0")); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(e.versionDir("beta", "2.0.0"), "voicego-engine-beta"), []byte("broken"), 0o755)
	_, err = mgr.Update(t.Context(), UpdateRequest{Name: "beta"})
	assertExitCode(t, err, 5)
}

func TestCatalogPluginVersionMismatchRejected(t *testing.T) {
	e := newTestEnv(t)
	v1 := mustBundle(t, e, "beta", "1.0.0")
	v2 := mustBundle(t, e, "beta", "2.0.0")
	installCatalogVersion(t, e, "beta", "1.0.0", map[string]string{"1.0.0": v1})

	buildIdx := func(engine, key, bundlePath, pluginVersion string) string {
		t.Helper()
		cat := buildCatalogFixture(t, catalogPluginSpec{
			Key:          engine,
			PublisherKey: e.pubB64,
			SourceRepo:   "https://example.test/repo",
			Versions:     map[string]string{key: bundlePath},
			Mutate: func(p *CatalogPlugin) {
				cv := p.Versions[key]
				cv.PluginVersion = pluginVersion
				p.Versions[key] = cv
			},
		})
		idx, _, _ := e.catalog(cat, true)
		return idx
	}

	// A catalog version key that disagrees with plugin_version must fail
	// validation instead of being silently retargeted during update/install.
	for name, pv := range map[string]string{
		"mismatch": "9.9.9",
		"missing":  "",
	} {
		t.Run("update "+name, func(t *testing.T) {
			idx := buildIdx("beta", "2.0.0", v2, pv)
			mgr := catalogMgr(e, idx)
			_, err := mgr.Update(t.Context(), UpdateRequest{Name: "beta"})
			assertExitCode(t, err, 3)
			ledger, _, lerr := LoadLedger(e.paths, "beta")
			requireNoError(t, lerr, "load ledger")
			if ledger.Active != "1.0.0" {
				t.Fatalf("ledger changed after rejected update: %+v", ledger)
			}
			if pathExists(e.versionDir("beta", "2.0.0")) {
				t.Fatal("rejected update created a version directory")
			}
		})
		t.Run("install "+name, func(t *testing.T) {
			vGamma := mustBundle(t, e, "gamma", "1.0.0")
			idx := buildIdx("gamma", "1.0.0", vGamma, pv)
			mgr := catalogMgr(e, idx)
			_, err := mgr.Install(t.Context(), InstallRequest{Name: "gamma"})
			assertExitCode(t, err, 3)
			if pathExists(e.versionDir("gamma", "1.0.0")) {
				t.Fatal("rejected install created a version directory")
			}
		})
	}

	// Semver-equivalent build metadata is accepted; the catalog key remains the
	// canonical installed version.
	t.Run("semver-equivalent metadata", func(t *testing.T) {
		v2meta := mustBundle(t, e, "beta", "2.0.0+build.5")
		idx := buildIdx("beta", "2.0.0", v2meta, "2.0.0+build.5")
		mgr := catalogMgr(e, idx)
		res, err := mgr.Update(t.Context(), UpdateRequest{Name: "beta"})
		requireNoError(t, err, "update with equivalent build metadata")
		if res.Action != "updated" || res.Version != "2.0.0" || res.PreviousVersion != "1.0.0" {
			t.Fatalf("update result = %+v", res)
		}
		ledger, _, err := LoadLedger(e.paths, "beta")
		requireNoError(t, err, "load ledger")
		if ledger.Active != "2.0.0" {
			t.Fatalf("ledger active = %q, want catalog key 2.0.0", ledger.Active)
		}
		if !pathExists(e.versionDir("beta", "2.0.0")) {
			t.Fatal("version directory not named after the catalog version key")
		}
	})
}

func fileInfoModTime(t *testing.T, p string) time.Time {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatalf("stat %s: %v", p, err)
	}
	return fi.ModTime()
}

func TestRollbackLifecycleAndDryRun(t *testing.T) {
	e := newTestEnv(t)
	v1, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
	v2, _ := e.bundle(bundleSpec{Engine: "beta", Version: "2.0.0", Sign: true})
	bundles := map[string]string{"1.0.0": v1, "2.0.0": v2}
	installCatalogVersion(t, e, "beta", "1.0.0", bundles)
	idx := signedCatalogIndex(t, e, "beta", bundles)
	mgr := catalogMgr(e, idx)

	// Fresh install has no previous version.
	_, err := mgr.Rollback(t.Context(), RollbackRequest{Name: "beta"})
	assertExitCode(t, err, 5)

	_, err = mgr.Update(t.Context(), UpdateRequest{Name: "beta"})
	requireNoError(t, err, "update to 2.0.0")

	// Usage and unknown plugin errors.
	_, err = mgr.Rollback(t.Context(), RollbackRequest{})
	assertExitCode(t, err, 2)
	_, err = mgr.Rollback(t.Context(), RollbackRequest{Name: "../beta"})
	assertExitCode(t, err, 2)
	_, err = mgr.Rollback(t.Context(), RollbackRequest{Name: "missing"})
	assertExitCode(t, err, 5)

	// Dry-run plans the rollback without changing state.
	res, err := mgr.Rollback(t.Context(), RollbackRequest{Name: "beta", DryRun: true})
	requireNoError(t, err, "rollback dry-run")
	if !res.DryRun || res.Changed || res.Version != "1.0.0" || res.PreviousVersion != "2.0.0" {
		t.Fatalf("dry-run rollback result = %+v", res)
	}
	if res.Plan == nil || res.Plan.SymlinkTarget != symlinkTargetFor("beta", "1.0.0") || res.Plan.VersionDir != e.versionDir("beta", "1.0.0") {
		t.Fatalf("dry-run rollback plan = %+v", res.Plan)
	}
	ledger, _, err := LoadLedger(e.paths, "beta")
	requireNoError(t, err, "load ledger")
	if ledger.Active != "2.0.0" {
		t.Fatalf("dry-run changed ledger: %+v", ledger)
	}

	// Real rollback swaps active/previous and updates symlink.
	res, err = mgr.Rollback(t.Context(), RollbackRequest{Name: "beta"})
	requireNoError(t, err, "rollback")
	if res.Action != "rolled-back" || !res.Changed || res.Version != "1.0.0" || res.PreviousVersion != "2.0.0" {
		t.Fatalf("rollback result = %+v", res)
	}
	if symlinkTarget(t, e.symlink("beta")) != symlinkTargetFor("beta", "1.0.0") {
		t.Fatalf("symlink after rollback = %q", symlinkTarget(t, e.symlink("beta")))
	}
	ledger, _, err = LoadLedger(e.paths, "beta")
	requireNoError(t, err, "load ledger")
	if ledger.Active != "1.0.0" || ledger.Previous != "2.0.0" {
		t.Fatalf("ledger after rollback = %+v", ledger)
	}
	if !pathExists(e.versionDir("beta", "1.0.0")) || !pathExists(e.versionDir("beta", "2.0.0")) {
		t.Fatal("rollback pruned a retained version")
	}

	// Second rollback toggles back.
	res, err = mgr.Rollback(t.Context(), RollbackRequest{Name: "beta"})
	requireNoError(t, err, "second rollback")
	if res.Version != "2.0.0" || res.PreviousVersion != "1.0.0" {
		t.Fatalf("second rollback result = %+v", res)
	}
}

func TestRollbackV1ManifestWithoutEngineDefaults(t *testing.T) {
	// Regression: a v1 manifest may omit engine_defaults entirely; rollback
	// must not dereference a nil EngineDefaults pointer.
	e := newTestEnv(t)
	v1, _ := e.bundle(bundleSpec{
		Engine: "beta", Version: "1.0.0", Sign: true, NoTemplate: true,
		Mutate: func(m *Manifest) { m.EngineDefaults = nil },
	})
	v2, _ := e.bundle(bundleSpec{Engine: "beta", Version: "2.0.0", Sign: true})
	bundles := map[string]string{"1.0.0": v1, "2.0.0": v2}
	installCatalogVersion(t, e, "beta", "1.0.0", bundles)
	idx := signedCatalogIndex(t, e, "beta", bundles)
	mgr := catalogMgr(e, idx)
	_, err := mgr.Update(t.Context(), UpdateRequest{Name: "beta"})
	requireNoError(t, err, "update to 2.0.0")

	res, err := mgr.Rollback(t.Context(), RollbackRequest{Name: "beta"})
	requireNoError(t, err, "rollback to v1 manifest without engine_defaults")
	if res.Action != "rolled-back" || res.Version != "1.0.0" || res.PreviousVersion != "2.0.0" {
		t.Fatalf("rollback result = %+v", res)
	}
	ledger, has, err := LoadLedger(e.paths, "beta")
	requireNoError(t, err, "load ledger")
	if !has || ledger.Active != "1.0.0" || ledger.Previous != "2.0.0" {
		t.Fatalf("ledger after rollback = %+v", ledger)
	}
	if symlinkTarget(t, e.symlink("beta")) != symlinkTargetFor("beta", "1.0.0") {
		t.Fatalf("symlink after rollback = %q", symlinkTarget(t, e.symlink("beta")))
	}
}

func TestRollbackValidationAndConformance(t *testing.T) {
	setup := func(t *testing.T) (*testEnv, *Manager) {
		t.Helper()
		e := newTestEnv(t)
		v1, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
		v2, _ := e.bundle(bundleSpec{Engine: "beta", Version: "2.0.0", Sign: true})
		bundles := map[string]string{"1.0.0": v1, "2.0.0": v2}
		installCatalogVersion(t, e, "beta", "1.0.0", bundles)
		idx := signedCatalogIndex(t, e, "beta", bundles)
		mgr := catalogMgr(e, idx)
		_, err := mgr.Update(t.Context(), UpdateRequest{Name: "beta"})
		requireNoError(t, err, "update to 2.0.0")
		return e, mgr
	}

	t.Run("missing previous dir", func(t *testing.T) {
		e, mgr := setup(t)
		if err := os.RemoveAll(e.versionDir("beta", "1.0.0")); err != nil {
			t.Fatal(err)
		}
		_, err := mgr.Rollback(t.Context(), RollbackRequest{Name: "beta"})
		assertExitCode(t, err, 5)
	})

	t.Run("corrupt previous dir", func(t *testing.T) {
		e, mgr := setup(t)
		if err := os.Remove(filepath.Join(e.versionDir("beta", "1.0.0"), "plugin.json")); err != nil {
			t.Fatal(err)
		}
		_, err := mgr.Rollback(t.Context(), RollbackRequest{Name: "beta"})
		assertExitCode(t, err, 3)
	})

	t.Run("manifest digest mismatch", func(t *testing.T) {
		e, mgr := setup(t)
		ledger, _, err := LoadLedger(e.paths, "beta")
		requireNoError(t, err, "load ledger")
		rec := ledger.Versions["1.0.0"]
		if rec == nil {
			t.Fatal("missing version record for 1.0.0")
		}
		rec.ManifestSHA256 = strings.Repeat("0", 64)
		requireNoError(t, SaveLedger(e.paths, ledger), "save ledger")
		_, err = mgr.Rollback(t.Context(), RollbackRequest{Name: "beta"})
		assertExitCode(t, err, 3)
	})

	t.Run("missing previous metadata", func(t *testing.T) {
		e, mgr := setup(t)
		ledger, _, err := LoadLedger(e.paths, "beta")
		requireNoError(t, err, "load ledger")
		delete(ledger.Versions, "1.0.0")
		requireNoError(t, SaveLedger(e.paths, ledger), "save ledger")
		_, err = mgr.Rollback(t.Context(), RollbackRequest{Name: "beta"})
		assertExitCode(t, err, 3)
	})

	t.Run("invalid previous semver", func(t *testing.T) {
		e, mgr := setup(t)
		ledger, _, err := LoadLedger(e.paths, "beta")
		requireNoError(t, err, "load ledger")
		ledger.Previous = "v1"
		requireNoError(t, SaveLedger(e.paths, ledger), "save ledger")
		_, err = mgr.Rollback(t.Context(), RollbackRequest{Name: "beta"})
		assertExitCode(t, err, 3)
	})

	t.Run("previous equals active", func(t *testing.T) {
		e, mgr := setup(t)
		ledger, _, err := LoadLedger(e.paths, "beta")
		requireNoError(t, err, "load ledger")
		ledger.Previous = ledger.Active
		requireNoError(t, SaveLedger(e.paths, ledger), "save ledger")
		_, err = mgr.Rollback(t.Context(), RollbackRequest{Name: "beta"})
		assertExitCode(t, err, 5)
	})

	t.Run("missing symlink", func(t *testing.T) {
		e, mgr := setup(t)
		if err := os.Remove(e.symlink("beta")); err != nil {
			t.Fatal(err)
		}
		_, err := mgr.Rollback(t.Context(), RollbackRequest{Name: "beta"})
		assertExitCode(t, err, 5)
	})

	t.Run("wrong symlink", func(t *testing.T) {
		e, mgr := setup(t)
		if err := os.Remove(e.symlink("beta")); err != nil {
			t.Fatal(err)
		}
		requireNoError(t, os.Symlink(symlinkTargetFor("beta", "1.0.0"), e.symlink("beta")), "create wrong symlink")
		_, err := mgr.Rollback(t.Context(), RollbackRequest{Name: "beta"})
		assertExitCode(t, err, 5)
	})

	t.Run("config schema validation", func(t *testing.T) {
		e := newTestEnv(t)
		schema := &enginehost.PluginConfigSchema{
			Schema:         1,
			AdditionalKeys: true,
			Fields: []enginehost.PluginConfigField{{
				Key: "voice", Type: "string", Required: true,
				Enum: json.RawMessage(`["en"]`),
			}},
		}
		v1, _ := e.bundle(bundleSpec{
			Engine: "beta", Version: "1.0.0", Sign: true,
			Template: "voice = \"en\"\n", Schema: schema,
		})
		v2, _ := e.bundle(bundleSpec{Engine: "beta", Version: "2.0.0", Sign: true})
		bundles := map[string]string{"1.0.0": v1, "2.0.0": v2}
		installCatalogVersion(t, e, "beta", "1.0.0", bundles)
		idx := signedCatalogIndex(t, e, "beta", bundles)
		mgr := catalogMgr(e, idx)
		_, err := mgr.Update(t.Context(), UpdateRequest{Name: "beta"})
		requireNoError(t, err, "update to 2.0.0")
		writeTestFile(t, e.paths.EngineConfigPath("beta"), []byte("voice = \"de\"\n"), 0o600)
		_, err = mgr.Rollback(t.Context(), RollbackRequest{Name: "beta"})
		assertExitCode(t, err, 3)
	})

	t.Run("conformance failure", func(t *testing.T) {
		e, mgr := setup(t)
		strict := catalogMgr(e, "", func(o *Options) {
			o.NoCheck = false
			o.ConformanceTimeout = 5 * time.Second
		})
		_ = mgr
		_, err := strict.Rollback(t.Context(), RollbackRequest{Name: "beta"})
		assertExitCode(t, err, 4)
		ledger, _, lerr := LoadLedger(e.paths, "beta")
		requireNoError(t, lerr, "load ledger")
		if ledger.Active != "2.0.0" || ledger.Previous != "1.0.0" {
			t.Fatalf("ledger after failed rollback = %+v", ledger)
		}
		if symlinkTarget(t, e.symlink("beta")) != symlinkTargetFor("beta", "2.0.0") {
			t.Fatal("failed rollback changed symlink")
		}
	})
}
