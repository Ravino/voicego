package pluginmgr

import (
	"os"
	"path/filepath"
	"testing"

	"voicego/internal/configedit"
)

func installGenericWithAsset(t *testing.T, w *genericAssetWorld, opts map[string]string) (*Manager, string, string) {
	t.Helper()
	e := w.e
	mgr := w.manager()
	ctx := t.Context()
	if _, err := mgr.Install(ctx, InstallRequest{Name: "custom", Version: "1.0.0", NoAssets: true}); err != nil {
		t.Fatalf("install engine: %v", err)
	}
	if _, err := InstallAssets(ctx, mgr, AssetInstallRequest{
		Engine: "custom", Assets: []string{"voice-small"}, InstallOptions: opts,
	}); err != nil {
		t.Fatalf("install asset: %v", err)
	}
	assetPath := filepath.Join(e.paths.EngineDataDir("custom"), "voice-small")
	return mgr, e.paths.EngineConfigPath("custom"), assetPath
}

func recoverOne(t *testing.T, mgr *Manager) ReconcileResult {
	t.Helper()
	var rec ReconcileResult
	err := mgr.withLock(t.Context(), func(_ *configedit.Service, got *ReconcileResult) error {
		if got != nil {
			rec = *got
		}
		return nil
	})
	requireNoError(t, err, "recover")
	return rec
}

func TestUnifiedRemovePurgeRecoveryRestoresAndFinalizes(t *testing.T) {
	t.Run("rollback after asset move restores plugin and asset", func(t *testing.T) {
		w := newGenericAssetWorld(t, "1.0.0", "voice-small", "1.0.0", nil)
		e := w.e
		mgr, cfgPath, assetPath := installGenericWithAsset(t, w, nil)
		cfgBefore, err := os.ReadFile(cfgPath)
		requireNoError(t, err, "read config")
		_ = assetPath

		runExpectingCrash(t, "pluginmgr.after-asset-move", func() {
			_, _ = mgr.Remove(t.Context(), RemoveRequest{Name: "custom", Purge: true})
		})
		mustJournalPending(t, e)
		if pathExists(assetPath) {
			t.Fatal("asset was not moved aside before crash")
		}
		rec := recoverOne(t, mgr)
		if len(rec.Events) != 1 || rec.Events[0].Action != "rolled_back" {
			t.Fatalf("recovery events = %+v", rec.Events)
		}
		mustNoJournal(t, e)
		if !pathExists(assetPath) || !pathExists(AssetLedgerPath(e.paths, "custom")) || !pathExists(e.ledgerPath("custom")) {
			t.Fatal("rollback did not restore plugin and asset state")
		}
		if !pathExists(e.symlink("custom")) || !pathExists(e.versionDir("custom", "1.0.0")) {
			t.Fatal("rollback did not restore plugin activation")
		}
		got, rerr := os.ReadFile(cfgPath)
		requireNoError(t, rerr, "read restored config")
		if string(got) != string(cfgBefore) {
			t.Fatalf("config changed during rollback: %q", got)
		}
		vr, verr := VerifyAssets(t.Context(), mgr, AssetVerifyRequest{Engine: "custom"})
		requireNoError(t, verr, "verify asset after rollback")
		if !vr.OK || len(vr.Assets) != 1 || vr.Assets[0].State != "ok" {
			t.Fatalf("verify after rollback = %+v", vr)
		}
	})

	t.Run("forward finalize after ledger removes plugin and asset state", func(t *testing.T) {
		w := newGenericAssetWorld(t, "1.0.0", "voice-small", "1.0.0", nil)
		e := w.e
		mgr, cfgPath, assetPath := installGenericWithAsset(t, w, nil)
		cfgBefore, err := os.ReadFile(cfgPath)
		requireNoError(t, err, "read config")

		runExpectingCrash(t, "pluginmgr.after-ledger", func() {
			_, _ = mgr.Remove(t.Context(), RemoveRequest{Name: "custom", Purge: true})
		})
		mustJournalPending(t, e)
		if pathExists(e.ledgerPath("custom")) || pathExists(AssetLedgerPath(e.paths, "custom")) {
			t.Fatal("ledgers were not removed before crash")
		}
		rec := recoverOne(t, mgr)
		if len(rec.Events) != 1 || rec.Events[0].Action != "finalized" {
			t.Fatalf("recovery events = %+v", rec.Events)
		}
		mustNoJournal(t, e)
		if pathExists(assetPath) || pathExists(AssetLedgerPath(e.paths, "custom")) || pathExists(e.ledgerPath("custom")) {
			t.Fatal("finalize left removed plugin or asset state")
		}
		got, rerr := os.ReadFile(cfgPath)
		requireNoError(t, rerr, "read config after finalize")
		if string(got) != string(cfgBefore) {
			t.Fatalf("config changed during finalize: %q", got)
		}
	})

	t.Run("forward finalize removes plugin and asset state", func(t *testing.T) {
		w := newGenericAssetWorld(t, "1.0.0", "voice-small", "1.0.0", nil)
		e := w.e
		mgr, cfgPath, assetPath := installGenericWithAsset(t, w, nil)
		cfgBefore, err := os.ReadFile(cfgPath)
		requireNoError(t, err, "read config")

		runExpectingCrash(t, "pluginmgr.FINALIZING", func() {
			_, _ = mgr.Remove(t.Context(), RemoveRequest{Name: "custom", Purge: true})
		})
		mustJournalPending(t, e)
		rec := recoverOne(t, mgr)
		if len(rec.Events) != 1 || rec.Events[0].Action != "finalized" {
			t.Fatalf("recovery events = %+v", rec.Events)
		}
		mustNoJournal(t, e)
		if pathExists(assetPath) || pathExists(AssetLedgerPath(e.paths, "custom")) || pathExists(e.ledgerPath("custom")) ||
			pathExists(e.symlink("custom")) || pathExists(e.versionDir("custom", "1.0.0")) {
			t.Fatal("forward recovery left removed plugin or asset state")
		}
		got, rerr := os.ReadFile(cfgPath)
		requireNoError(t, rerr, "read config after finalize")
		if string(got) != string(cfgBefore) {
			t.Fatalf("schema2 purge changed runtime config: %q", got)
		}
	})
}

func TestAssetRemoveJournalRollbackAndFinalize(t *testing.T) {
	t.Run("rollback after trash restores tree and ledger", func(t *testing.T) {
		w := newGenericAssetWorld(t, "1.0.0", "voice-small", "1.0.0", nil)
		e := w.e
		mgr, cfgPath, assetPath := installGenericWithAsset(t, w, nil)
		cfgBefore, err := os.ReadFile(cfgPath)
		requireNoError(t, err, "read config")

		runExpectingCrash(t, "pluginmgr.after-trash", func() {
			_, _ = RemoveAssets(t.Context(), mgr, AssetRemoveRequest{Engine: "custom", Assets: []string{"voice-small"}})
		})
		mustJournalPending(t, e)
		if pathExists(assetPath) {
			t.Fatal("asset was not moved aside")
		}
		rec := recoverOne(t, mgr)
		if len(rec.Events) != 1 || rec.Events[0].Action != "rolled_back" {
			t.Fatalf("recovery events = %+v", rec.Events)
		}
		mustNoJournal(t, e)
		if !pathExists(assetPath) || !pathExists(AssetLedgerPath(e.paths, "custom")) {
			t.Fatal("asset rollback did not restore tree or ledger")
		}
		got, rerr := os.ReadFile(cfgPath)
		requireNoError(t, rerr, "read config after rollback")
		if string(got) != string(cfgBefore) {
			t.Fatalf("asset remove rollback changed config: %q", got)
		}
	})

	t.Run("forward finalize drops asset and ledger", func(t *testing.T) {
		w := newGenericAssetWorld(t, "1.0.0", "voice-small", "1.0.0", nil)
		e := w.e
		mgr, _, assetPath := installGenericWithAsset(t, w, nil)

		runExpectingCrash(t, "pluginmgr.FINALIZING", func() {
			_, _ = RemoveAssets(t.Context(), mgr, AssetRemoveRequest{Engine: "custom", Assets: []string{"voice-small"}})
		})
		mustJournalPending(t, e)
		rec := recoverOne(t, mgr)
		if len(rec.Events) != 1 || rec.Events[0].Action != "finalized" {
			t.Fatalf("recovery events = %+v", rec.Events)
		}
		mustNoJournal(t, e)
		if pathExists(assetPath) || pathExists(AssetLedgerPath(e.paths, "custom")) {
			t.Fatal("asset remove finalize left asset tree or ledger")
		}
		if !pathExists(e.ledgerPath("custom")) || !pathExists(e.symlink("custom")) {
			t.Fatal("asset remove finalize touched plugin state")
		}
	})
}
