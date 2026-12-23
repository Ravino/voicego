package pluginmgr

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"

	"voicego/internal/configedit"
	"voicego/internal/testutil/failpoint"
)

// RecoveryEvent describes one action taken while reconciling a plugin journal.
type RecoveryEvent struct {
	JournalID string `json:"journal_id,omitempty"`
	Engine    string `json:"engine,omitempty"`
	Op        string `json:"op,omitempty"`
	Action    string `json:"action"` // finalized | rolled_back | partial | cleaned
	Detail    string `json:"detail,omitempty"`
}

// ReconcileResult summarizes plugin journal reconciliation.
type ReconcileResult struct {
	Events  []RecoveryEvent `json:"events,omitempty"`
	Pending bool            `json:"pending,omitempty"`
}

// ReconcilePluginJournal reconciles a pending plugin journal. The caller must
// hold the mutation lock. svc is used for transactional config restore.
func ReconcilePluginJournal(ctx context.Context, svc *configedit.Service) (*ReconcileResult, error) {
	if svc == nil {
		return nil, operationalf("reconcile requires configedit service")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	res := &ReconcileResult{}
	paths := svc.Paths
	j, ok, err := loadPluginJournal(paths)
	if err != nil {
		return nil, err
	}
	if !ok {
		return res, nil
	}
	ev, rerr := reconcileOne(ctx, svc, j, paths)
	if ev != nil {
		res.Events = append(res.Events, *ev)
	}
	if rerr != nil {
		res.Pending = true
		return res, rerr
	}
	return res, nil
}

func reconcileOne(ctx context.Context, svc *configedit.Service, j *PluginJournal, paths configedit.Paths) (*RecoveryEvent, error) {
	ev := &RecoveryEvent{JournalID: j.ID, Engine: j.Engine, Op: j.Op}
	failpoint.Hit("pluginmgr.recover")

	// Forward completion is valid only if all effects match the expected
	// post-transaction state.
	if j.State == JournalStateFinalizing || j.State == JournalStateActivating {
		ok, derr := journalForwardApplied(paths, j)
		if derr != nil {
			return nil, derr
		}
		if ok {
			// Complete forward cleanup. Removed bundles stay in .trash
			// for deferred cleanup (ADR-0017); never delete them here.
			if journalHasAssetTxn(j) {
				if err := cleanupAssetTxnArtifacts(j); err != nil {
					return nil, err
				}
			}
			if err := removePluginJournal(paths); err != nil {
				return nil, err
			}
			ev.Action = "finalized"
			ev.Detail = "transaction effects already applied; journal finalized"
			return ev, nil
		}
	}

	// Verify state is either before or after (or partially moved) before
	// rolling back. Any foreign divergence leaves the journal in place.
	if err := checkRecoveryDivergence(paths, j); err != nil {
		return nil, err
	}

	pending, err := rollbackJournal(ctx, svc, paths, j)
	if err != nil {
		return nil, err
	}
	if pending {
		ev.Action = "rolled_back"
		ev.Detail = "rolled back interrupted plugin transaction"
	} else {
		ev.Action = "rolled_back"
		ev.Detail = "rolled back interrupted transaction (nothing left to restore)"
	}
	return ev, nil
}

func journalForwardApplied(paths configedit.Paths, j *PluginJournal) (bool, error) {
	if j.AssetPending {
		return false, nil
	}
	assetOnly := journalIsAssetOnly(j)
	if !assetOnly {
		// Ledger state.
		curLedger, hasLedger, err := LoadLedger(paths, j.Engine)
		if err != nil {
			return false, err
		}
		if j.NewLedger == nil {
			if hasLedger {
				return false, nil
			}
		} else {
			if !hasLedger || !ledgersEqual(curLedger, j.NewLedger) {
				return false, nil
			}
		}
		// Symlink state.
		target, exists, err := readSymlink(j.SymlinkPath)
		if err != nil {
			return false, err
		}
		if j.NewSymlinkTarget == "" {
			if exists {
				return false, nil
			}
		} else if !exists || target != j.NewSymlinkTarget {
			return false, nil
		}
	}
	// Config files.
	if !fileMatchesState(j.DropInPath, j.DropInAfterExisted, j.DropInAfter) {
		return false, nil
	}
	if !fileMatchesState(j.ConfigPath, j.ConfigAfterExisted, j.ConfigAfter) {
		return false, nil
	}
	if j.VersionDir != "" && !assetOnly {
		fi, serr := os.Lstat(j.VersionDir)
		if j.Op == OpRemove {
			if serr == nil && fi.IsDir() {
				return false, nil
			}
		} else if serr != nil || !fi.IsDir() {
			return false, nil
		}
	}
	if journalHasAssetTxn(j) {
		ok, aerr := assetJournalForwardApplied(paths, j)
		if aerr != nil {
			return false, aerr
		}
		if !ok {
			return false, nil
		}
	}
	return true, nil
}

func journalHasAssetTxn(j *PluginJournal) bool {
	if j == nil {
		return false
	}
	return j.AssetTxn || j.OldAssetLedger != nil || j.NewAssetLedger != nil ||
		len(j.AssetStagingDirs) > 0 || len(j.AssetTargetDirs) > 0 ||
		len(j.AssetMoves) > 0 || len(j.AssetBackupDirs) > 0 || len(j.AssetRootDirs) > 0
}

// journalIsAssetOnly reports whether the journal belongs solely to an asset
// transaction and does not own the plugin activation ledger, symlink, or
// version directory.
func journalIsAssetOnly(j *PluginJournal) bool {
	if j == nil || !journalHasAssetTxn(j) {
		return false
	}
	return j.Op == OpAssetInstall || j.Op == OpAssetUpdate || j.Op == OpAssetRemove
}

func assetLedgerMatches(cur, want *AssetLedger) bool {
	curEmpty := cur == nil || len(cur.Assets) == 0
	wantEmpty := want == nil || len(want.Assets) == 0
	if curEmpty && wantEmpty {
		return true
	}
	if curEmpty || wantEmpty {
		return false
	}
	return assetLedgersEqual(cur, want)
}

func assetJournalForwardApplied(paths configedit.Paths, j *PluginJournal) (bool, error) {
	if j.AssetPending {
		return false, nil
	}
	cur, err := LoadAssetLedger(paths, j.Engine)
	if err != nil {
		if IsCode(err, configedit.ExitValidation) {
			return false, nil
		}
		return false, err
	}
	if !assetLedgerMatches(cur, j.NewAssetLedger) {
		return false, nil
	}
	for _, mv := range j.AssetMoves {
		if mv.Target == "" {
			continue
		}
		if mv.Removed {
			if _, serr := os.Lstat(mv.Target); serr == nil {
				return false, nil
			} else if !errors.Is(serr, os.ErrNotExist) {
				return false, wrapErr(configedit.ExitOperational, "recover", serr, "stat asset target %s", mv.Target)
			}
			continue
		}
		ok, merr := assetTargetMatchesNewLedger(mv.Target, j.NewAssetLedger)
		if merr != nil {
			return false, merr
		}
		if !ok {
			return false, nil
		}
	}
	for _, sd := range j.AssetStagingDirs {
		if sd == "" {
			continue
		}
		if _, serr := os.Lstat(sd); serr == nil {
			return false, nil
		} else if !errors.Is(serr, os.ErrNotExist) {
			return false, wrapErr(configedit.ExitOperational, "recover", serr, "stat asset staging %s", sd)
		}
	}
	return true, nil
}

func assetTargetMatchesEntry(target string, ledger *AssetLedger, entry *AssetLedgerEntry) (bool, error) {
	if ledger == nil || entry == nil {
		return false, nil
	}
	st, err := inspectAssetDirState(target, ledger, ledger.Engine, entry.InstallPath)
	if err != nil {
		return false, err
	}
	return st.Exists && st.Managed && st.Valid && !st.Modified, nil
}

func assetTargetMatchesNewLedger(target string, ledger *AssetLedger) (bool, error) {
	if ledger == nil {
		return false, nil
	}
	entry := assetLedgerEntryForPath(ledger, target)
	if entry == nil {
		return false, nil
	}
	return assetTargetMatchesEntry(target, ledger, entry)
}

func assetTargetMatchesOldLedger(target string, ledger *AssetLedger) (bool, error) {
	if ledger == nil {
		return false, nil
	}
	entry := assetLedgerEntryForPath(ledger, target)
	if entry == nil {
		return false, nil
	}
	return assetTargetMatchesEntry(target, ledger, entry)
}

func assetPathAbsent(path string) (bool, error) {
	_, err := os.Lstat(path)
	if err == nil {
		return false, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	return false, wrapErr(configedit.ExitOperational, "recover", err, "stat %s", path)
}

func cleanupAssetTxnArtifacts(j *PluginJournal) error {
	dirs := append([]string{}, j.AssetBackupDirs...)
	dirs = append(dirs, j.AssetStagingDirs...)
	dirs = append(dirs, j.AssetTrashDirs...)
	for _, d := range dirs {
		if d == "" {
			continue
		}
		if _, err := os.Lstat(d); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return wrapErr(configedit.ExitOperational, "recover", err, "stat asset cleanup path %s", d)
		}
		if err := removeTreeSafely(d); err != nil {
			return err
		}
	}
	cleanupAssetRoots(j.AssetRootDirs)
	return nil
}

func ledgersEqual(a, b *Ledger) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Engine != b.Engine || a.Active != b.Active || a.Previous != b.Previous ||
		a.DropInPath != b.DropInPath || a.DropInSHA256 != b.DropInSHA256 ||
		a.ConfigPath != b.ConfigPath || a.ConfigSeeded != b.ConfigSeeded ||
		a.ConfigSHA256AtInstall != b.ConfigSHA256AtInstall || a.Status != b.Status {
		return false
	}
	if len(a.Versions) != len(b.Versions) {
		return false
	}
	for k, va := range a.Versions {
		vb, ok := b.Versions[k]
		if !ok || !reflect.DeepEqual(va, vb) {
			return false
		}
	}
	return true
}

func readSymlink(path string) (target string, exists bool, err error) {
	if path == "" {
		return "", false, nil
	}
	fi, lerr := os.Lstat(path)
	if lerr != nil {
		if errors.Is(lerr, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, wrapErr(configedit.ExitOperational, "recover", lerr, "stat symlink %s", path)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		return "", true, conflictf("recovery found non-symlink at %s", path)
	}
	t, rerr := os.Readlink(path)
	if rerr != nil {
		return "", true, wrapErr(configedit.ExitOperational, "recover", rerr, "read symlink %s", path)
	}
	return t, true, nil
}

func fileMatchesState(path string, existed bool, data []byte) bool {
	if path == "" {
		return true
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return !existed && errors.Is(err, os.ErrNotExist)
	}
	if !existed {
		return false
	}
	if !fi.Mode().IsRegular() {
		return false
	}
	cur, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return bytes.Equal(cur, data)
}

func checkRecoveryDivergence(paths configedit.Paths, j *PluginJournal) error {
	// The activation symlink may be absent, old or new. A non-symlink is a
	// hard conflict and is rejected by readSymlink.
	target, exists, err := readSymlink(j.SymlinkPath)
	if err != nil {
		return err
	}
	if exists && target != j.OldSymlinkTarget && target != j.NewSymlinkTarget {
		return conflictf("plugin journal %s: activation symlink %s points to unexpected %q", j.ID, j.SymlinkPath, target)
	}
	// Config files touched by the transaction must match their before state,
	// their after state, or the expected partial state (absent for deletes).
	check := func(path string, beforeHave bool, before []byte, afterHave bool, after []byte) error {
		if path == "" {
			return nil
		}
		cur, err := os.ReadFile(path)
		curExists := err == nil
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return wrapErr(configedit.ExitOperational, "recover", err, "read %s", path)
		}
		beforeMatch := (beforeHave && curExists && bytes.Equal(cur, before)) || (!beforeHave && !curExists)
		afterMatch := (afterHave && curExists && bytes.Equal(cur, after)) || (!afterHave && !curExists)
		if !beforeMatch && !afterMatch {
			return conflictf("plugin journal %s: %s was modified outside the transaction; refusing to roll back", j.ID, path)
		}
		return nil
	}
	if err := check(j.DropInPath, j.DropInExisted, j.DropInBefore, j.DropInAfterExisted, j.DropInAfter); err != nil {
		return err
	}
	if err := check(j.ConfigPath, j.ConfigExisted, j.ConfigBefore, j.ConfigAfterExisted, j.ConfigAfter); err != nil {
		if len(j.ConfigIntermediate) == 0 && !j.ConfigIntermediateExisted {
			return err
		}
		cur, cerr := os.ReadFile(j.ConfigPath)
		curExists := cerr == nil
		if cerr != nil && !errors.Is(cerr, os.ErrNotExist) {
			return err
		}
		intermediateMatch := (j.ConfigIntermediateExisted && curExists && bytes.Equal(cur, j.ConfigIntermediate)) ||
			(!j.ConfigIntermediateExisted && !curExists)
		if !intermediateMatch {
			return err
		}
	}
	if journalHasAssetTxn(j) {
		cur, lerr := LoadAssetLedger(paths, j.Engine)
		if lerr != nil {
			return conflictf("plugin journal %s: asset ledger cannot be verified (%v); refusing to roll back", j.ID, lerr)
		}
		oldMatch := assetLedgerMatches(cur, j.OldAssetLedger)
		newMatch := assetLedgerMatches(cur, j.NewAssetLedger)
		if !oldMatch && !newMatch {
			return conflictf("plugin journal %s: asset ledger was modified outside the transaction; refusing to roll back", j.ID)
		}
		seenTargets := map[string]bool{}
		checkTarget := func(target string) error {
			if target == "" || seenTargets[target] {
				return nil
			}
			seenTargets[target] = true
			fi, serr := os.Lstat(target)
			if serr != nil {
				if errors.Is(serr, os.ErrNotExist) {
					return nil
				}
				return wrapErr(configedit.ExitOperational, "recover", serr, "stat asset directory %s", target)
			}
			if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
				return conflictf("plugin journal %s: asset destination %s is not a real directory; refusing to roll back", j.ID, target)
			}
			oldOK, oerr := assetTargetMatchesOldLedger(target, j.OldAssetLedger)
			if oerr != nil {
				return oerr
			}
			newOK, nerr := assetTargetMatchesNewLedger(target, j.NewAssetLedger)
			if nerr != nil {
				return nerr
			}
			if !oldOK && !newOK {
				return conflictf("plugin journal %s: asset directory %s was modified outside the transaction; refusing to roll back", j.ID, target)
			}
			return nil
		}
		for _, target := range j.AssetTargetDirs {
			if err := checkTarget(target); err != nil {
				return err
			}
		}
		for _, mv := range j.AssetMoves {
			if err := checkTarget(mv.Target); err != nil {
				return err
			}
		}
		for _, sd := range j.AssetStagingDirs {
			if sd == "" {
				continue
			}
			fi, serr := os.Lstat(sd)
			if serr != nil {
				if errors.Is(serr, os.ErrNotExist) {
					continue
				}
				return wrapErr(configedit.ExitOperational, "recover", serr, "stat asset staging %s", sd)
			}
			if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
				return conflictf("plugin journal %s: asset staging %s is not a real directory; refusing to roll back", j.ID, sd)
			}
		}
		for _, rd := range j.AssetRootDirs {
			if rd == "" {
				continue
			}
			fi, serr := os.Lstat(rd)
			if serr != nil {
				if errors.Is(serr, os.ErrNotExist) {
					continue
				}
				return wrapErr(configedit.ExitOperational, "recover", serr, "stat asset root %s", rd)
			}
			if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
				return conflictf("plugin journal %s: asset root %s is not a real directory; refusing to roll back", j.ID, rd)
			}
		}
	}
	return nil
}

func rollbackJournal(ctx context.Context, svc *configedit.Service, paths configedit.Paths, j *PluginJournal) (bool, error) {
	// 1. Restore trashed version directories first (remove rollback).
	for orig, trash := range j.TrashMoves {
		if trash == "" {
			continue
		}
		if _, terr := os.Lstat(trash); terr != nil {
			if errors.Is(terr, os.ErrNotExist) {
				if _, oerr := os.Lstat(orig); oerr == nil {
					continue // already restored
				}
			}
			return true, wrapErr(configedit.ExitOperational, "recover", terr, "trash entry %s", trash)
		}
		if _, oerr := os.Lstat(orig); oerr == nil {
			return true, conflictf("plugin journal %s: cannot restore %s; destination exists", j.ID, orig)
		}
		if err := os.MkdirAll(filepath.Dir(orig), 0o755); err != nil {
			return true, wrapErr(configedit.ExitOperational, "recover", err, "create restore parent for %s", orig)
		}
		if err := os.Rename(trash, orig); err != nil {
			return true, wrapErr(configedit.ExitOperational, "recover", err, "restore %s", orig)
		}
	}
	// 2. Restore activation symlink.
	if j.SymlinkPath != "" {
		if j.OldSymlinkTarget == "" {
			if err := removeSymlinkIfExists(j.SymlinkPath, j.NewSymlinkTarget); err != nil {
				return true, err
			}
		} else {
			if err := setSymlinkAtomic(j.SymlinkPath, j.OldSymlinkTarget); err != nil {
				return true, err
			}
		}
	}
	// 3. Restore plugin ledger (asset-only journals never own it).
	if !journalIsAssetOnly(j) {
		if j.OldLedger != nil {
			if err := SaveLedger(paths, j.OldLedger); err != nil {
				return true, err
			}
		} else {
			if err := DeleteLedger(paths, j.Engine); err != nil {
				return true, err
			}
		}
	}
	// 3b. Remove committed asset directories and restore the asset ledger.
	if journalHasAssetTxn(j) {
		for _, mv := range j.AssetMoves {
			if mv.Target == "" {
				continue
			}
			targetExists := true
			if _, serr := os.Lstat(mv.Target); serr != nil {
				if errors.Is(serr, os.ErrNotExist) {
					targetExists = false
				} else {
					return true, wrapErr(configedit.ExitOperational, "recover", serr, "stat asset directory %s", mv.Target)
				}
			}
			if targetExists {
				newOK, nerr := assetTargetMatchesNewLedger(mv.Target, j.NewAssetLedger)
				if nerr != nil {
					return true, nerr
				}
				oldOK, oerr := assetTargetMatchesOldLedger(mv.Target, j.OldAssetLedger)
				if oerr != nil {
					return true, oerr
				}
				if newOK || oldOK {
					// A target matching the old ledger is already restored (or
					// was never moved); a target matching only the new ledger
					// is a committed destination that must be rolled back.
					if !oldOK {
						if err := removeTreeSafely(mv.Target); err != nil {
							return true, err
						}
						_ = syncDir(filepath.Dir(mv.Target))
						targetExists = false
					} else {
						continue
					}
				} else {
					return true, conflictf("asset directory %s was modified outside the transaction; refusing to roll back", mv.Target)
				}
			}
			if !mv.HadOld || mv.Backup == "" {
				continue
			}
			if _, berr := os.Lstat(mv.Backup); berr != nil {
				if errors.Is(berr, os.ErrNotExist) {
					return true, conflictf("plugin journal %s: backup %s for %s is missing", j.ID, mv.Backup, mv.Target)
				}
				return true, wrapErr(configedit.ExitOperational, "recover", berr, "stat asset backup %s", mv.Backup)
			}
			if targetExists {
				return true, conflictf("plugin journal %s: cannot restore asset %s; destination exists", j.ID, mv.Target)
			}
			if err := os.MkdirAll(filepath.Dir(mv.Target), 0o700); err != nil {
				return true, wrapErr(configedit.ExitOperational, "recover", err, "create asset restore parent for %s", mv.Target)
			}
			if err := os.Rename(mv.Backup, mv.Target); err != nil {
				return true, wrapErr(configedit.ExitOperational, "recover", err, "restore asset %s", mv.Target)
			}
			_ = syncDir(filepath.Dir(mv.Target))
		}
		for _, sd := range j.AssetStagingDirs {
			if sd == "" {
				continue
			}
			if _, err := os.Lstat(sd); err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return true, wrapErr(configedit.ExitOperational, "recover", err, "stat asset staging %s", sd)
			}
			if err := removeTreeSafely(sd); err != nil {
				return true, err
			}
		}
		if j.OldAssetLedger != nil {
			if len(j.OldAssetLedger.Assets) == 0 {
				if err := DeleteAssetLedger(paths, j.Engine); err != nil {
					return true, err
				}
			} else if err := SaveAssetLedger(paths, j.OldAssetLedger); err != nil {
				return true, err
			}
		} else {
			if err := DeleteAssetLedger(paths, j.Engine); err != nil {
				return true, err
			}
		}
		for _, d := range j.AssetBackupDirs {
			if d == "" {
				continue
			}
			if _, err := os.Lstat(d); err == nil {
				_ = removeTreeSafely(d)
			}
		}
		for _, d := range j.AssetTrashDirs {
			if d == "" {
				continue
			}
			if _, err := os.Lstat(d); err == nil {
				_ = removeTreeSafely(d)
			}
		}
		cleanupAssetRoots(j.AssetRootDirs)
	}
	// 4. Restore config files transactionally.
	var edits []configedit.Edit
	addRestore := func(path string, existed bool, before []byte, mode uint32) {
		if path == "" {
			return
		}
		cur, err := os.ReadFile(path)
		curExists := err == nil
		if existed {
			if curExists && bytes.Equal(cur, before) {
				return
			}
			edits = append(edits, EditReplaceFile(path, before))
		} else {
			if !curExists {
				return
			}
			edits = append(edits, EditDeleteFile(path))
		}
	}
	addRestore(j.DropInPath, j.DropInExisted, j.DropInBefore, j.DropInModeBefore)
	addRestore(j.ConfigPath, j.ConfigExisted, j.ConfigBefore, j.ConfigModeBefore)
	if len(edits) > 0 {
		cs, err := svc.PlanWithOptions(ctx, edits, configedit.PlanOptions{})
		if err != nil {
			return true, err
		}
		if _, err := svc.ApplyLocked(ctx, cs, configedit.ApplyOptions{
			Force: true, ActorUID: svc.ActorUID, Command: "plugin recovery", SkipPluginReconcile: true,
		}); err != nil {
			return true, err
		}
		restoreMode(j.DropInPath, j.DropInExisted, j.DropInModeBefore)
		restoreMode(j.ConfigPath, j.ConfigExisted, j.ConfigModeBefore)
	}
	// 5. Remove created version directory.
	if j.VersionDirCreated && j.VersionDir != "" {
		if err := removeTreeSafely(j.VersionDir); err != nil {
			return true, err
		}
	}
	// 6. Clean staging.
	if j.StagingDir != "" {
		if err := removeTreeSafely(j.StagingDir); err != nil {
			return true, err
		}
	}
	// 7. Clean trash dirs if empty.
	for _, d := range j.TrashDirs {
		if d != "" {
			_ = os.Remove(d)
		}
	}
	// 8. Remove journal last.
	if err := failpoint.Hit("pluginmgr.recover.before-journal-remove"); err != nil {
		return true, err
	}
	if err := removePluginJournal(paths); err != nil {
		return true, err
	}
	return true, nil
}

func restoreMode(path string, existed bool, mode uint32) {
	if path == "" || !existed || mode == 0 {
		return
	}
	_ = os.Chmod(path, os.FileMode(mode)&0o777)
}

func removeSymlinkIfExists(path, expectTarget string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return wrapErr(configedit.ExitOperational, "recover", err, "stat symlink %s", path)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		return conflictf("recovery found non-symlink at %s", path)
	}
	if expectTarget != "" {
		t, rerr := os.Readlink(path)
		if rerr == nil && t != expectTarget {
			return conflictf("plugin journal: symlink %s points to %q, expected %q", path, t, expectTarget)
		}
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return wrapErr(configedit.ExitOperational, "recover", err, "remove symlink %s", path)
	}
	return syncDir(filepath.Dir(path))
}

func removeTreeSafely(path string) error {
	if path == "" || path == "/" {
		return operationalf("refusing to remove unsafe path %q", path)
	}
	if err := os.RemoveAll(path); err != nil {
		return wrapErr(configedit.ExitOperational, "recover", err, "remove %s", path)
	}
	return nil
}

// JournalStatus reports whether a plugin journal is pending.
func JournalStatus(paths configedit.Paths) (bool, error) {
	_, ok, err := loadPluginJournal(paths)
	return ok, err
}
