package pluginmgr

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func installedBetaWithPrevious(t *testing.T, e *testEnv, adjust ...func(*Options)) (*Manager, string) {
	t.Helper()
	v1, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
	v2, _ := e.bundle(bundleSpec{Engine: "beta", Version: "2.0.0", Sign: true})
	bundles := map[string]string{"1.0.0": v1, "2.0.0": v2}
	idx := signedCatalogIndex(t, e, "beta", bundles)
	mgr := catalogMgr(e, idx, adjust...)
	_, err := mgr.Install(t.Context(), InstallRequest{Name: "beta", Version: "1.0.0"})
	requireNoError(t, err, "install beta 1.0.0")
	_, err = mgr.Update(t.Context(), UpdateRequest{Name: "beta"})
	requireNoError(t, err, "update beta to 2.0.0")
	return mgr, e.paths.EngineConfigPath("beta")
}

func TestRemoveNonPurgeKeepsConfigAndTrashesVersions(t *testing.T) {
	e := newTestEnv(t)
	mgr, cfgPath := installedBetaWithPrevious(t, e)
	cfgBefore, err := os.ReadFile(cfgPath)
	requireNoError(t, err, "read seeded config")
	if !pathExists(e.dropIn("beta")) {
		t.Fatal("drop-in missing before remove")
	}

	res, err := mgr.Remove(t.Context(), RemoveRequest{Name: "beta"})
	requireNoError(t, err, "remove beta")
	if res.Action != "remove" || !res.Changed || res.Version != "2.0.0" {
		t.Fatalf("remove result = %+v", res)
	}
	if res.Message != "removed beta (2.0.0)" {
		t.Fatalf("remove message = %q", res.Message)
	}
	if res.DropInPath != e.dropIn("beta") || res.ConfigPath != cfgPath {
		t.Fatalf("remove paths = %+v", res)
	}
	if pathExists(e.ledgerPath("beta")) || pathExists(e.symlink("beta")) || pathExists(e.dropIn("beta")) {
		t.Fatal("remove left ledger, symlink or drop-in")
	}
	if pathExists(e.versionDir("beta", "1.0.0")) || pathExists(e.versionDir("beta", "2.0.0")) {
		t.Fatal("remove left version directories in place")
	}
	cfgAfter, err := os.ReadFile(cfgPath)
	requireNoError(t, err, "config kept after non-purge remove")
	if string(cfgAfter) != string(cfgBefore) {
		t.Fatalf("config changed on remove: %q", cfgAfter)
	}

	entries := e.trashEntries(t)
	if len(entries) != 1 || !strings.HasPrefix(entries[0], "beta-") {
		t.Fatalf("trash entries = %v", entries)
	}
	trashDir := filepath.Join(e.trashRoot(), entries[0])
	if mode := modeOf(t, trashDir); mode != 0o700 {
		t.Fatalf("trash dir mode = %o", mode)
	}
	if mode := modeOf(t, e.trashRoot()); mode != 0o700 {
		t.Fatalf("trash root mode = %o", mode)
	}
	for _, v := range []string{"1.0.0", "2.0.0"} {
		if !pathExists(filepath.Join(trashDir, v, "voicego-engine-beta")) {
			t.Fatalf("trashed version %s missing binary", v)
		}
	}
	metaPath := filepath.Join(trashDir, "trash.json")
	if mode := modeOf(t, metaPath); mode != 0o600 {
		t.Fatalf("trash.json mode = %o", mode)
	}
	raw, err := os.ReadFile(metaPath)
	requireNoError(t, err, "read trash.json")
	var meta map[string]any
	requireNoError(t, json.Unmarshal(raw, &meta), "parse trash.json")
	if meta["schema_version"] != float64(1) || meta["engine"] != "beta" || meta["removed_at"] == "" {
		t.Fatalf("trash.json = %v", meta)
	}

	// A subsequent operation cleans the deferred trash when no daemon runs.
	_, err = mgr.Remove(t.Context(), RemoveRequest{Name: "beta"})
	assertExitCode(t, err, 5)
	if got := e.trashEntries(t); len(got) != 0 {
		t.Fatalf("trash not cleaned: %v", got)
	}
	if pathExists(e.trashRoot()) {
		t.Fatal("empty .trash directory not removed")
	}
}

func TestRemovePurgeDeletesConfigAndTrash(t *testing.T) {
	e := newTestEnv(t)
	mgr, cfgPath := installedBetaWithPrevious(t, e)
	res, err := mgr.Remove(t.Context(), RemoveRequest{Name: "beta", Purge: true})
	requireNoError(t, err, "remove purge")
	if !res.Changed || res.Message != "removed beta (2.0.0) and deleted engine config" {
		t.Fatalf("purge result = %+v", res)
	}
	if pathExists(cfgPath) {
		t.Fatal("purge left engine config")
	}
	if pathExists(e.dropIn("beta")) || pathExists(e.ledgerPath("beta")) || pathExists(e.symlink("beta")) {
		t.Fatal("purge left managed state")
	}
	if pathExists(e.trashRoot()) {
		t.Fatal("purge left trash directory")
	}
}

func TestRemoveModifiedDropInAndConfigForce(t *testing.T) {
	t.Run("drop-in modification", func(t *testing.T) {
		e := newTestEnv(t)
		mgr, cfgPath := installedBetaWithPrevious(t, e)
		orig, err := os.ReadFile(e.dropIn("beta"))
		requireNoError(t, err, "read drop-in")
		writeTestFile(t, e.dropIn("beta"), append(orig, []byte("# operator edit\n")...), 0o644)
		writeTestFile(t, cfgPath, []byte("voice = \"fr\"\n"), 0o600)

		_, err = mgr.Remove(t.Context(), RemoveRequest{Name: "beta"})
		assertExitCode(t, err, 5)
		if !pathExists(e.ledgerPath("beta")) {
			t.Fatal("rejected remove changed state")
		}
		_, err = mgr.Remove(t.Context(), RemoveRequest{Name: "beta", Purge: true})
		assertExitCode(t, err, 5)

		res, err := mgr.Remove(t.Context(), RemoveRequest{Name: "beta", Purge: true, Force: true})
		requireNoError(t, err, "force remove")
		foundDropIn, foundConfig := false, false
		for _, w := range res.Warnings {
			if strings.Contains(w, "operator-modified drop-in") {
				foundDropIn = true
			}
			if strings.Contains(w, "operator-modified engine config") {
				foundConfig = true
			}
		}
		if !foundDropIn || !foundConfig {
			t.Fatalf("force warnings = %v", res.Warnings)
		}
		if pathExists(e.dropIn("beta")) || pathExists(cfgPath) {
			t.Fatal("force purge left files")
		}
	})

	t.Run("config modification only", func(t *testing.T) {
		e := newTestEnv(t)
		mgr, cfgPath := installedBetaWithPrevious(t, e)
		writeTestFile(t, cfgPath, []byte("voice = \"fr\"\n"), 0o600)
		_, err := mgr.Remove(t.Context(), RemoveRequest{Name: "beta", Purge: true})
		assertExitCode(t, err, 5)
		if !pathExists(cfgPath) || !pathExists(e.ledgerPath("beta")) {
			t.Fatal("rejected purge changed state")
		}
		res, err := mgr.Remove(t.Context(), RemoveRequest{Name: "beta", Purge: true, Force: true})
		requireNoError(t, err, "force purge modified config")
		if pathExists(cfgPath) {
			t.Fatal("force purge left modified config")
		}
		found := false
		for _, w := range res.Warnings {
			if strings.Contains(w, "operator-modified engine config") {
				found = true
			}
		}
		if !found {
			t.Fatalf("warnings = %v", res.Warnings)
		}
	})
}

func TestRemoveRootEntryAndFallbackConfigPath(t *testing.T) {
	e := newTestEnv(t)
	bundle, _ := e.bundle(bundleSpec{Engine: "alpha", Version: "1.0.0", Sign: true})
	mgr := e.manager()
	_, err := mgr.Install(t.Context(), InstallRequest{File: bundle})
	requireNoError(t, err, "install alpha")
	if pathExists(e.dropIn("alpha")) {
		t.Fatal("root-entry install created a drop-in")
	}

	res, err := mgr.Remove(t.Context(), RemoveRequest{Name: "alpha"})
	requireNoError(t, err, "remove alpha")
	if !res.RootEntry {
		t.Fatalf("root entry flag = %v", res.RootEntry)
	}
	foundWarning := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "root config entry for alpha remains") {
			foundWarning = true
		}
	}
	if !foundWarning {
		t.Fatalf("root entry warnings = %v", res.Warnings)
	}
	rootData, err := os.ReadFile(e.rootPath)
	requireNoError(t, err, "read root config")
	if !strings.Contains(string(rootData), `name = "alpha"`) {
		t.Fatal("remove modified root config entry")
	}
	if !pathExists(e.alphaPath) {
		t.Fatal("non-purge remove deleted alpha config")
	}

	// Missing ledger ConfigPath falls back to root entry or default path.
	betaBundle, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
	_, err = mgr.Install(t.Context(), InstallRequest{File: betaBundle})
	requireNoError(t, err, "install beta")
	ledger, has, lerr := LoadLedger(e.paths, "beta")
	requireNoError(t, lerr, "load beta ledger")
	if !has {
		t.Fatal("beta ledger missing")
	}
	ledger.ConfigPath = ""
	requireNoError(t, SaveLedger(e.paths, ledger), "save beta ledger")
	res, err = mgr.Remove(t.Context(), RemoveRequest{Name: "beta"})
	requireNoError(t, err, "remove beta with empty ledger config path")
	if res.ConfigPath != e.paths.EngineConfigPath("beta") {
		t.Fatalf("fallback config path = %q", res.ConfigPath)
	}
	if !pathExists(e.paths.EngineConfigPath("beta")) {
		t.Fatal("fallback config was deleted without purge")
	}

	// Reinstall and purge alpha: config is deleted but root entry remains.
	_, err = mgr.Install(t.Context(), InstallRequest{File: bundle})
	requireNoError(t, err, "reinstall alpha")
	res, err = mgr.Remove(t.Context(), RemoveRequest{Name: "alpha", Purge: true})
	requireNoError(t, err, "purge alpha")
	if pathExists(e.alphaPath) {
		t.Fatal("purge left alpha config")
	}
	if res.Message != "removed alpha (1.0.0) and deleted engine config" {
		t.Fatalf("purge message = %q", res.Message)
	}
}

func TestRemoveDryRunAndBrokenSymlink(t *testing.T) {
	e := newTestEnv(t)
	mgr, cfgPath := installedBetaWithPrevious(t, e)

	res, err := mgr.Remove(t.Context(), RemoveRequest{Name: "beta", DryRun: true})
	requireNoError(t, err, "remove dry-run")
	if !res.DryRun || res.Changed || res.Version != "2.0.0" || res.Plan == nil {
		t.Fatalf("dry-run result = %+v", res)
	}
	if res.Plan.RemoveDropIn != true || res.Plan.RemoveConfig != false {
		t.Fatalf("dry-run plan = %+v", res.Plan)
	}
	if len(res.Plan.MoveVersions) != 2 || res.Plan.TrashDir == "" || !strings.HasPrefix(filepath.Base(res.Plan.TrashDir), "beta-") {
		t.Fatalf("dry-run moves = %+v trash=%q", res.Plan.MoveVersions, res.Plan.TrashDir)
	}
	if res.Message != "dry-run: would remove beta (2.0.0)" {
		t.Fatalf("dry-run message = %q", res.Message)
	}
	if !pathExists(e.ledgerPath("beta")) || !pathExists(e.dropIn("beta")) || !pathExists(cfgPath) {
		t.Fatal("dry-run changed state")
	}
	res, err = mgr.Remove(t.Context(), RemoveRequest{Name: "beta", DryRun: true, Purge: true})
	requireNoError(t, err, "remove purge dry-run")
	if !res.Plan.RemoveConfig || !strings.Contains(res.Message, "and purge engine config") {
		t.Fatalf("purge dry-run = %+v", res)
	}

	// Broken symlink target blocks removal.
	link := e.symlink("beta")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	requireNoError(t, os.Symlink("wrong-target", link), "create wrong symlink")
	_, err = mgr.Remove(t.Context(), RemoveRequest{Name: "beta"})
	assertExitCode(t, err, 5)

	// Missing symlink is only a warning.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	res, err = mgr.Remove(t.Context(), RemoveRequest{Name: "beta"})
	requireNoError(t, err, "remove missing symlink")
	found := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "activation symlink is already absent") {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing symlink warnings = %v", res.Warnings)
	}

	// Usage and unknown plugin errors.
	_, err = mgr.Remove(t.Context(), RemoveRequest{Name: ""})
	assertExitCode(t, err, 2)
	_, err = mgr.Remove(t.Context(), RemoveRequest{Name: "../beta"})
	assertExitCode(t, err, 2)
	_, err = mgr.Remove(t.Context(), RemoveRequest{Name: "missing"})
	assertExitCode(t, err, 5)
}

func TestCleanupTrashWithVerifiedRuntime(t *testing.T) {
	e := newTestEnv(t)
	mgr := e.manager()
	requireNoError(t, mgr.cleanupTrash(t.Context()), "cleanupTrash empty")
	if err := os.MkdirAll(e.trashRoot(), 0o700); err != nil {
		t.Fatal(err)
	}
	// Valid entry.
	valid := filepath.Join(e.trashRoot(), "beta-20261222T100000Z-aaaa")
	writeTestFile(t, filepath.Join(valid, "trash.json"), []byte(`{"schema_version":1,"engine":"beta","removed_at":"2026-12-22T10:00:00Z"}`), 0o600)
	writeTestFile(t, filepath.Join(valid, "1.0.0", "file"), []byte("x"), 0o600)
	// Ambiguous entry without marker.
	ambiguous := filepath.Join(e.trashRoot(), "beta-20261222T100000Z-bbbb")
	writeTestFile(t, filepath.Join(ambiguous, "1.0.0", "file"), []byte("x"), 0o600)
	// Invalid marker.
	invalid := filepath.Join(e.trashRoot(), "beta-20261222T100000Z-cccc")
	writeTestFile(t, filepath.Join(invalid, "trash.json"), []byte(`{"schema_version":2,"engine":"beta"}`), 0o600)

	requireNoError(t, mgr.cleanupTrash(t.Context()), "cleanupTrash no runtime")
	if pathExists(valid) {
		t.Fatal("valid trash entry not cleaned")
	}
	if !pathExists(ambiguous) || !pathExists(invalid) {
		t.Fatal("cleanup removed ambiguous or invalid trash entries")
	}

	// With a verified runtime nothing is cleaned.
	valid2 := filepath.Join(e.trashRoot(), "beta-20261222T100001Z-dddd")
	writeTestFile(t, filepath.Join(valid2, "trash.json"), []byte(`{"schema_version":1,"engine":"beta","removed_at":"2026-12-22T10:00:01Z"}`), 0o600)
	e.writeRuntimeFixture(t, 3)
	vmgr := verifiedManager(e)
	requireNoError(t, vmgr.cleanupTrash(t.Context()), "cleanupTrash verified runtime")
	if !pathExists(valid2) {
		t.Fatal("cleanup removed trash while verified runtime present")
	}
}

func TestRemovePurgeWithVerifiedRuntimeWarns(t *testing.T) {
	e := newTestEnv(t)
	bundle, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
	mgr0 := e.manager()
	_, err := mgr0.Install(t.Context(), InstallRequest{File: bundle, NoReload: true})
	requireNoError(t, err, "install beta")
	e.writeRuntimeFixture(t, 5)
	vmgr := verifiedManager(e)
	res, err := vmgr.Remove(t.Context(), RemoveRequest{Name: "beta", Purge: true, NoReload: true})
	requireNoError(t, err, "remove purge with runtime")
	found := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "trash was cleaned while a daemon is running") {
			found = true
		}
	}
	if !found {
		t.Fatalf("warnings = %v", res.Warnings)
	}
	if pathExists(e.trashRoot()) {
		t.Fatal("purge left trash")
	}
}
