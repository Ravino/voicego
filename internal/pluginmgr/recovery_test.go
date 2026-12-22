package pluginmgr

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"voicego/internal/configedit"
	"voicego/internal/testutil/failpoint"
)

// simulatedCrash stands in for an abrupt process death: failpoints panic
// instead of returning an error, so transaction compensation does not run and
// the journal is left behind for recovery.
type simulatedCrash struct {
	step string
}

func runExpectingCrash(t *testing.T, step string, fn func()) {
	t.Helper()
	var got any
	func() {
		restore := failpoint.SetHook(failpoint.HookFunc(func(name string) error {
			if name == step {
				panic(simulatedCrash{step: name})
			}
			return nil
		}))
		defer restore()
		defer func() { got = recover() }()
		fn()
	}()
	if _, ok := got.(simulatedCrash); !ok {
		t.Fatalf("expected simulated crash at %s, got %v", step, got)
	}
}

func mustJournalPending(t *testing.T, e *testEnv) {
	t.Helper()
	pending, err := JournalStatus(e.paths)
	requireNoError(t, err, "journal status")
	if !pending {
		t.Fatal("expected a pending plugin journal")
	}
}

func mustNoJournal(t *testing.T, e *testEnv) {
	t.Helper()
	pending, err := JournalStatus(e.paths)
	requireNoError(t, err, "journal status")
	if pending {
		t.Fatal("expected no pending plugin journal")
	}
}

func recoveryFor(t *testing.T, res *OperationResult, engine, op, action string) RecoveryEvent {
	t.Helper()
	for _, ev := range res.Recovery {
		if ev.Engine == engine && ev.Op == op && ev.Action == action {
			return ev
		}
	}
	t.Fatalf("recovery event %s/%s/%s not found in %+v", engine, op, action, res.Recovery)
	return RecoveryEvent{}
}

func gammaBundle(t *testing.T, e *testEnv) string {
	t.Helper()
	b, _ := e.bundle(bundleSpec{Engine: "gamma", Version: "1.0.0", Sign: true})
	return b
}

func triggerRecoveryWithGamma(t *testing.T, mgr *Manager, gamma string) *OperationResult {
	t.Helper()
	res, err := mgr.Install(t.Context(), InstallRequest{File: gamma})
	requireNoError(t, err, "install gamma after crash")
	if res.Engine != "gamma" {
		t.Fatalf("trigger engine = %q", res.Engine)
	}
	return res
}

func TestReconcilePluginJournalNilServiceAndEmpty(t *testing.T) {
	_, err := ReconcilePluginJournal(t.Context(), nil)
	assertExitCode(t, err, 1)

	e := newTestEnv(t)
	mgr := e.manager()
	requireNoError(t, mgr.withLock(t.Context(), func(svc *configedit.Service, _ *ReconcileResult) error {
		res, rerr := ReconcilePluginJournal(t.Context(), svc)
		requireNoError(t, rerr, "reconcile empty")
		if len(res.Events) != 0 || res.Pending {
			t.Fatalf("empty reconcile = %+v", res)
		}
		return nil
	}), "withLock empty reconcile")
}

func TestCrashInstallRecoveryRollsBack(t *testing.T) {
	steps := []string{
		"pluginmgr.STAGED",
		"pluginmgr.before-symlink",
		"pluginmgr.after-config",
		"pluginmgr.after-symlink",
	}
	for _, step := range steps {
		t.Run(step, func(t *testing.T) {
			e := newTestEnv(t)
			bundle, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
			mgr := e.manager()
			runExpectingCrash(t, step, func() {
				_, _ = mgr.Install(t.Context(), InstallRequest{File: bundle})
			})
			mustJournalPending(t, e)

			res := triggerRecoveryWithGamma(t, mgr, gammaBundle(t, e))
			ev := recoveryFor(t, res, "beta", OpInstall, "rolled_back")
			if !strings.Contains(ev.Detail, "rolled back interrupted plugin transaction") {
				t.Fatalf("recovery detail = %q", ev.Detail)
			}
			mustNoJournal(t, e)
			if pathExists(e.ledgerPath("beta")) || pathExists(e.symlink("beta")) ||
				pathExists(e.dropIn("beta")) || pathExists(e.paths.EngineConfigPath("beta")) ||
				pathExists(e.versionDir("beta", "1.0.0")) {
				t.Fatal("recovery left partial install state")
			}
			if entries, rerr := os.ReadDir(filepath.Join(e.pluginsRoot(), ".staging")); rerr == nil {
				for _, ent := range entries {
					if strings.HasPrefix(ent.Name(), "beta-") {
						t.Fatalf("staging left behind: %s", ent.Name())
					}
				}
			}
			if !pathExists(e.symlink("gamma")) || !pathExists(e.ledgerPath("gamma")) {
				t.Fatal("gamma install did not complete after recovery")
			}
		})
	}
}

func TestCrashInstallRecoveryFinalizesForward(t *testing.T) {
	for _, step := range []string{"pluginmgr.after-ledger", "pluginmgr.FINALIZING"} {
		t.Run(step, func(t *testing.T) {
			e := newTestEnv(t)
			bundle, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
			mgr := e.manager()
			runExpectingCrash(t, step, func() {
				_, _ = mgr.Install(t.Context(), InstallRequest{File: bundle})
			})
			mustJournalPending(t, e)

			res := triggerRecoveryWithGamma(t, mgr, gammaBundle(t, e))
			ev := recoveryFor(t, res, "beta", OpInstall, "finalized")
			if !strings.Contains(ev.Detail, "already applied") {
				t.Fatalf("recovery detail = %q", ev.Detail)
			}
			mustNoJournal(t, e)
			ledger, has, err := LoadLedger(e.paths, "beta")
			requireNoError(t, err, "load beta ledger")
			if !has || ledger.Active != "1.0.0" || ledger.Previous != "" {
				t.Fatalf("beta ledger = %+v has=%v", ledger, has)
			}
			if !pathExists(e.symlink("beta")) || !pathExists(e.dropIn("beta")) ||
				!pathExists(e.paths.EngineConfigPath("beta")) ||
				!pathExists(e.versionDir("beta", "1.0.0")) {
				t.Fatal("forward-finalized install lost state")
			}
		})
	}
}

func TestCrashUpdateRecoveryRollsBackAndFinalizes(t *testing.T) {
	t.Run("rollback", func(t *testing.T) {
		e := newTestEnv(t)
		v1, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
		v2, _ := e.bundle(bundleSpec{Engine: "beta", Version: "2.0.0", Sign: true})
		bundles := map[string]string{"1.0.0": v1, "2.0.0": v2}
		idx := signedCatalogIndex(t, e, "beta", bundles)
		mgr := catalogMgr(e, idx)
		_, err := mgr.Install(t.Context(), InstallRequest{Name: "beta", Version: "1.0.0"})
		requireNoError(t, err, "install beta 1.0.0")

		runExpectingCrash(t, "pluginmgr.after-symlink", func() {
			_, _ = mgr.Update(t.Context(), UpdateRequest{Name: "beta"})
		})
		mustJournalPending(t, e)

		res := triggerRecoveryWithGamma(t, mgr, gammaBundle(t, e))
		recoveryFor(t, res, "beta", OpUpdate, "rolled_back")
		mustNoJournal(t, e)
		ledger, has, err := LoadLedger(e.paths, "beta")
		requireNoError(t, err, "load beta ledger")
		if !has || ledger.Active != "1.0.0" || ledger.Previous != "" {
			t.Fatalf("ledger after update rollback = %+v has=%v", ledger, has)
		}
		gotTarget, err := os.Readlink(e.symlink("beta"))
		requireNoError(t, err, "read beta symlink")
		wantTarget, _ := filepath.Rel(filepath.Dir(e.symlink("beta")), filepath.Join(e.versionDir("beta", "1.0.0"), "voicego-engine-beta"))
		if gotTarget != wantTarget {
			t.Fatalf("symlink = %q want %q", gotTarget, wantTarget)
		}
		if pathExists(e.versionDir("beta", "2.0.0")) {
			t.Fatal("update rollback left new version directory")
		}
		if !pathExists(e.versionDir("beta", "1.0.0")) {
			t.Fatal("update rollback lost old version directory")
		}
	})

	t.Run("finalize", func(t *testing.T) {
		e := newTestEnv(t)
		v1, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
		v2, _ := e.bundle(bundleSpec{Engine: "beta", Version: "2.0.0", Sign: true})
		bundles := map[string]string{"1.0.0": v1, "2.0.0": v2}
		idx := signedCatalogIndex(t, e, "beta", bundles)
		mgr := catalogMgr(e, idx)
		_, err := mgr.Install(t.Context(), InstallRequest{Name: "beta", Version: "1.0.0"})
		requireNoError(t, err, "install beta 1.0.0")

		runExpectingCrash(t, "pluginmgr.FINALIZING", func() {
			_, _ = mgr.Update(t.Context(), UpdateRequest{Name: "beta"})
		})
		mustJournalPending(t, e)

		res := triggerRecoveryWithGamma(t, mgr, gammaBundle(t, e))
		recoveryFor(t, res, "beta", OpUpdate, "finalized")
		mustNoJournal(t, e)
		ledger, has, err := LoadLedger(e.paths, "beta")
		requireNoError(t, err, "load beta ledger")
		if !has || ledger.Active != "2.0.0" || ledger.Previous != "1.0.0" {
			t.Fatalf("ledger after update finalize = %+v has=%v", ledger, has)
		}
		for _, v := range []string{"1.0.0", "2.0.0"} {
			if !pathExists(e.versionDir("beta", v)) {
				t.Fatalf("update finalize lost version %s", v)
			}
		}
	})
}

func TestCrashRollbackRecovery(t *testing.T) {
	t.Run("rollback", func(t *testing.T) {
		e := newTestEnv(t)
		mgr, _ := installedBetaWithPrevious(t, e)
		runExpectingCrash(t, "pluginmgr.after-symlink", func() {
			_, _ = mgr.Rollback(t.Context(), RollbackRequest{Name: "beta"})
		})
		mustJournalPending(t, e)

		res := triggerRecoveryWithGamma(t, mgr, gammaBundle(t, e))
		recoveryFor(t, res, "beta", OpRollback, "rolled_back")
		mustNoJournal(t, e)
		ledger, has, err := LoadLedger(e.paths, "beta")
		requireNoError(t, err, "load beta ledger")
		if !has || ledger.Active != "2.0.0" || ledger.Previous != "1.0.0" {
			t.Fatalf("ledger after rollback recovery = %+v has=%v", ledger, has)
		}
		gotTarget, err := os.Readlink(e.symlink("beta"))
		requireNoError(t, err, "read beta symlink")
		wantTarget, _ := filepath.Rel(filepath.Dir(e.symlink("beta")), filepath.Join(e.versionDir("beta", "2.0.0"), "voicego-engine-beta"))
		if gotTarget != wantTarget {
			t.Fatalf("symlink = %q want %q", gotTarget, wantTarget)
		}
		if !pathExists(e.versionDir("beta", "1.0.0")) || !pathExists(e.versionDir("beta", "2.0.0")) {
			t.Fatal("rollback recovery lost version directories")
		}
	})

	t.Run("finalize", func(t *testing.T) {
		e := newTestEnv(t)
		mgr, _ := installedBetaWithPrevious(t, e)
		runExpectingCrash(t, "pluginmgr.FINALIZING", func() {
			_, _ = mgr.Rollback(t.Context(), RollbackRequest{Name: "beta"})
		})
		mustJournalPending(t, e)

		res := triggerRecoveryWithGamma(t, mgr, gammaBundle(t, e))
		recoveryFor(t, res, "beta", OpRollback, "finalized")
		mustNoJournal(t, e)
		ledger, has, err := LoadLedger(e.paths, "beta")
		requireNoError(t, err, "load beta ledger")
		if !has || ledger.Active != "1.0.0" || ledger.Previous != "2.0.0" {
			t.Fatalf("ledger after rollback finalize = %+v has=%v", ledger, has)
		}
		if !pathExists(e.versionDir("beta", "1.0.0")) || !pathExists(e.versionDir("beta", "2.0.0")) {
			t.Fatal("rollback finalize lost version directories")
		}
	})
}

func TestCrashRemoveRecovery(t *testing.T) {
	t.Run("rollback after trash", func(t *testing.T) {
		e := newTestEnv(t)
		mgr, cfgPath := installedBetaWithPrevious(t, e)
		cfgBefore, err := os.ReadFile(cfgPath)
		requireNoError(t, err, "read config before remove")
		dropInBefore, err := os.ReadFile(e.dropIn("beta"))
		requireNoError(t, err, "read drop-in before remove")

		runExpectingCrash(t, "pluginmgr.after-trash", func() {
			_, _ = mgr.Remove(t.Context(), RemoveRequest{Name: "beta"})
		})
		mustJournalPending(t, e)

		res := triggerRecoveryWithGamma(t, mgr, gammaBundle(t, e))
		recoveryFor(t, res, "beta", OpRemove, "rolled_back")
		mustNoJournal(t, e)
		ledger, has, err := LoadLedger(e.paths, "beta")
		requireNoError(t, err, "load beta ledger")
		if !has || ledger.Active != "2.0.0" || ledger.Previous != "1.0.0" {
			t.Fatalf("ledger after remove rollback = %+v has=%v", ledger, has)
		}
		if !pathExists(e.symlink("beta")) || !pathExists(e.versionDir("beta", "1.0.0")) || !pathExists(e.versionDir("beta", "2.0.0")) {
			t.Fatal("remove rollback did not restore symlink and versions")
		}
		cfgAfter, err := os.ReadFile(cfgPath)
		requireNoError(t, err, "read restored config")
		if string(cfgAfter) != string(cfgBefore) {
			t.Fatalf("restored config = %q", cfgAfter)
		}
		dropInAfter, err := os.ReadFile(e.dropIn("beta"))
		requireNoError(t, err, "read restored drop-in")
		if string(dropInAfter) != string(dropInBefore) {
			t.Fatalf("restored drop-in = %q", dropInAfter)
		}
		if entries := e.trashEntries(t); len(entries) != 0 {
			t.Fatalf("trash entries after rollback = %v", entries)
		}
	})

	t.Run("finalize non-purge", func(t *testing.T) {
		e := newTestEnv(t)
		mgr, cfgPath := installedBetaWithPrevious(t, e)
		runExpectingCrash(t, "pluginmgr.FINALIZING", func() {
			_, _ = mgr.Remove(t.Context(), RemoveRequest{Name: "beta"})
		})
		mustJournalPending(t, e)

		res := triggerRecoveryWithGamma(t, mgr, gammaBundle(t, e))
		recoveryFor(t, res, "beta", OpRemove, "finalized")
		mustNoJournal(t, e)
		if pathExists(e.ledgerPath("beta")) || pathExists(e.symlink("beta")) || pathExists(e.dropIn("beta")) {
			t.Fatal("remove finalize left managed state")
		}
		if pathExists(e.versionDir("beta", "1.0.0")) || pathExists(e.versionDir("beta", "2.0.0")) {
			t.Fatal("remove finalize restored version directories")
		}
		if !pathExists(cfgPath) {
			t.Fatal("non-purge remove finalize deleted engine config")
		}
		entries := e.trashEntries(t)
		if len(entries) != 1 || !strings.HasPrefix(entries[0], "beta-") {
			t.Fatalf("trash entries after remove finalize = %v", entries)
		}
		trashDir := filepath.Join(e.trashRoot(), entries[0])
		if !pathExists(filepath.Join(trashDir, "1.0.0")) || !pathExists(filepath.Join(trashDir, "2.0.0")) {
			t.Fatal("remove finalize did not keep versions in trash")
		}
	})

	t.Run("purge rollback restores config mode", func(t *testing.T) {
		e := newTestEnv(t)
		mgr, cfgPath := installedBetaWithPrevious(t, e)
		cfgBefore, err := os.ReadFile(cfgPath)
		requireNoError(t, err, "read config")
		requireNoError(t, os.Chmod(cfgPath, 0o640), "chmod config")
		dropInBefore, err := os.ReadFile(e.dropIn("beta"))
		requireNoError(t, err, "read drop-in")

		runExpectingCrash(t, "pluginmgr.after-trash", func() {
			_, _ = mgr.Remove(t.Context(), RemoveRequest{Name: "beta", Purge: true})
		})
		mustJournalPending(t, e)
		if pathExists(cfgPath) || pathExists(e.dropIn("beta")) {
			t.Fatal("purge crash before rollback did not delete files")
		}

		res := triggerRecoveryWithGamma(t, mgr, gammaBundle(t, e))
		recoveryFor(t, res, "beta", OpRemove, "rolled_back")
		mustNoJournal(t, e)
		cfgAfter, err := os.ReadFile(cfgPath)
		requireNoError(t, err, "read restored config")
		if string(cfgAfter) != string(cfgBefore) {
			t.Fatalf("restored config = %q", cfgAfter)
		}
		if mode := modeOf(t, cfgPath); mode != 0o640 {
			t.Fatalf("restored config mode = %o want 640", mode)
		}
		dropInAfter, err := os.ReadFile(e.dropIn("beta"))
		requireNoError(t, err, "read restored drop-in")
		if string(dropInAfter) != string(dropInBefore) {
			t.Fatalf("restored drop-in = %q", dropInAfter)
		}
		if mode := modeOf(t, e.dropIn("beta")); mode != 0o644 {
			t.Fatalf("restored drop-in mode = %o want 644", mode)
		}
		if !pathExists(e.ledgerPath("beta")) || !pathExists(e.symlink("beta")) {
			t.Fatal("purge rollback did not restore ledger or symlink")
		}
	})
}

func TestRecoveryDivergencePreservesJournal(t *testing.T) {
	e := newTestEnv(t)
	bundle, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
	mgr := e.manager()
	runExpectingCrash(t, "pluginmgr.after-config", func() {
		_, _ = mgr.Install(t.Context(), InstallRequest{File: bundle})
	})
	mustJournalPending(t, e)
	origDropIn, err := os.ReadFile(e.dropIn("beta"))
	requireNoError(t, err, "read drop-in after crash")
	writeTestFile(t, e.dropIn("beta"), append(origDropIn, []byte("# operator edit during crash\n")...), 0o644)

	gamma := gammaBundle(t, e)
	_, err = mgr.Install(t.Context(), InstallRequest{File: gamma})
	assertExitCode(t, err, 5)
	if !strings.Contains(err.Error(), "was modified outside the transaction; refusing to roll back") {
		t.Fatalf("divergence error = %v", err)
	}
	mustJournalPending(t, e)
	if pathExists(e.symlink("gamma")) || pathExists(e.ledgerPath("gamma")) {
		t.Fatal("gamma installed despite unresolved journal divergence")
	}
	if pathExists(e.ledgerPath("beta")) {
		t.Fatal("divergent journal was rolled back")
	}
	if !pathExists(e.symlink("beta")) {
		t.Fatal("divergent journal symlink disappeared unexpectedly")
	}

	// Restoring the expected post-config content lets recovery roll back.
	dropInAfter, err := os.ReadFile(e.dropIn("beta"))
	_ = dropInAfter
	requireNoError(t, err, "drop-in still present")
	journal, has, err := loadPluginJournal(e.paths)
	requireNoError(t, err, "load journal")
	if !has {
		t.Fatal("journal disappeared")
	}
	writeTestFile(t, e.dropIn("beta"), journal.DropInAfter, 0o644)

	res, err := mgr.Install(t.Context(), InstallRequest{File: gamma})
	requireNoError(t, err, "install gamma after divergence resolved")
	recoveryFor(t, res, "beta", OpInstall, "rolled_back")
	mustNoJournal(t, e)
	if pathExists(e.dropIn("beta")) || pathExists(e.versionDir("beta", "1.0.0")) {
		t.Fatal("recovery after divergence left beta state")
	}
}

func TestRecoveryPendingFailpointKeepsJournal(t *testing.T) {
	e := newTestEnv(t)
	bundle, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
	mgr := e.manager()
	runExpectingCrash(t, "pluginmgr.after-symlink", func() {
		_, _ = mgr.Install(t.Context(), InstallRequest{File: bundle})
	})
	mustJournalPending(t, e)

	svc, err := mgr.NewService()
	requireNoError(t, err, "new configedit service")
	lock, err := configedit.AcquireLock(e.paths.MutationLock(), mgr.LockTimeout)
	requireNoError(t, err, "acquire mutation lock")

	restore := failpoint.SetHook(failpoint.HookFunc(func(name string) error {
		if name == "pluginmgr.recover.before-journal-remove" {
			return os.ErrPermission
		}
		return nil
	}))
	rr, reconcileErr := ReconcilePluginJournal(t.Context(), svc)
	restore()
	lock.Release()
	if reconcileErr == nil {
		t.Fatal("expected reconcile failure at before-journal-remove")
	}
	if rr == nil || !rr.Pending {
		t.Fatalf("reconcile result = %+v", rr)
	}
	mustJournalPending(t, e)
	if pathExists(e.symlink("beta")) || pathExists(e.ledgerPath("beta")) {
		t.Fatal("partial rollback left forward install state")
	}

	res := triggerRecoveryWithGamma(t, mgr, gammaBundle(t, e))
	recoveryFor(t, res, "beta", OpInstall, "rolled_back")
	mustNoJournal(t, e)
}
