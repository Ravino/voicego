package pluginmgr

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"voicego/internal/configedit"
	"voicego/internal/ctlrt"
	"voicego/internal/testutil/failpoint"
)

// RemoveRequest configures plugin removal.
type RemoveRequest struct {
	Name     string
	Purge    bool
	Force    bool
	DryRun   bool
	NoReload bool
}

type trashMeta struct {
	SchemaVersion int    `json:"schema_version"`
	Engine        string `json:"engine"`
	RemovedAt     string `json:"removed_at"`
}

func (m *Manager) nowTime() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func fileModePerm(path string) (uint32, bool, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, false, nil
		}
		return 0, false, err
	}
	return uint32(fi.Mode().Perm()), true, nil
}

// Remove deactivates and removes an installed plugin. Version directories are
// moved to the trash (kept for deferred deletion) and the activation symlink
// and managed drop-in are removed; the engine config is kept unless --purge.
func (m *Manager) Remove(ctx context.Context, req RemoveRequest) (*OperationResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	engine := strings.TrimSpace(req.Name)
	if engine == "" || !validEngineName(engine) {
		return nil, usagef("remove requires a valid plugin name")
	}
	res := &OperationResult{Action: "remove", Engine: engine}
	err := m.withLock(ctx, func(svc *configedit.Service, rec *ReconcileResult) error {
		if rec != nil {
			res.Recovery = append(res.Recovery, rec.Events...)
		}
		old, has, lerr := LoadLedger(m.Paths, engine)
		if lerr != nil {
			return lerr
		}
		if !has {
			return conflictf("plugin %q is not installed", engine)
		}
		rootState, rerr := LoadRootState(ctx, m.Root)
		if rerr != nil {
			return rerr
		}
		_, hasRoot := rootState.RootEntries[engine]
		res.RootEntry = hasRoot

		link := symlinkPath(m, engine)
		actualTarget, linkExists, serr := readSymlink(link)
		if serr != nil {
			return serr
		}
		if linkExists && old.Active != "" {
			wantAbs := filepath.Clean(filepath.Join(versionDir(m, engine, old.Active), EngineBinaryName(engine)))
			gotAbs := actualTarget
			if !filepath.IsAbs(gotAbs) {
				gotAbs = filepath.Join(filepath.Dir(link), gotAbs)
			}
			if filepath.Clean(gotAbs) != wantAbs {
				return conflictf("activation symlink %s points to %q, not active version %s; refusing to remove broken plugin state", link, actualTarget, old.Active)
			}
		}
		if !linkExists {
			res.Warnings = append(res.Warnings, "activation symlink is already absent")
		}

		dropInPath := old.DropInPath
		var dropInExists bool
		var dropInData []byte
		var dropInMode uint32
		dropInRemoved := false
		if dropInPath != "" {
			exists, data, owned, derr := dropInOwnershipMatches(dropInPath, old)
			if derr != nil {
				return derr
			}
			if exists {
				if !owned && !req.Force {
					return conflictf("drop-in %s was modified outside voicego plugin management; use --force to remove it", dropInPath)
				}
				mode, _, merr := fileModePerm(dropInPath)
				if merr != nil {
					return wrapErr(configedit.ExitOperational, "remove", merr, "stat drop-in %s", dropInPath)
				}
				dropInExists = true
				dropInData = data
				dropInMode = mode
				dropInRemoved = true
				if !owned {
					res.Warnings = append(res.Warnings, "removing operator-modified drop-in "+dropInPath+" (--force)")
				}
			} else {
				res.Warnings = append(res.Warnings, "managed drop-in "+dropInPath+" is already absent")
			}
		}

		configPath := old.ConfigPath
		if configPath == "" {
			if e, ok := rootState.RootEntries[engine]; ok && strings.TrimSpace(e.Config) != "" {
				configPath = e.Config
			} else {
				def := m.Paths.EngineConfigPath(engine)
				if _, exists, rerr := readFileIfExists(def); rerr == nil && exists {
					configPath = def
				}
			}
		}
		configData, configExists, cerr := readFileIfExists(configPath)
		if cerr != nil {
			return cerr
		}
		configMode, _, merr := fileModePerm(configPath)
		if merr != nil {
			return wrapErr(configedit.ExitOperational, "remove", merr, "stat engine config %s", configPath)
		}
		removeConfig := req.Purge && configExists
		if removeConfig {
			modified := false
			if old.ConfigSHA256AtInstall != "" {
				modified = !strings.EqualFold(hashBytes(configData), old.ConfigSHA256AtInstall)
			} else {
				modified = true
			}
			if modified && !req.Force {
				return conflictf("engine config %s was modified since install; use --force with --purge to delete it", configPath)
			}
			if modified {
				res.Warnings = append(res.Warnings, "deleting operator-modified engine config "+configPath+" (--force)")
			}
		}

		// Collect installed version directories to move to trash.
		versionSet := map[string]bool{}
		for v := range old.Versions {
			versionSet[v] = true
		}
		if old.Active != "" {
			versionSet[old.Active] = true
		}
		if old.Previous != "" {
			versionSet[old.Previous] = true
		}
		var versions []string
		for v := range versionSet {
			versions = append(versions, v)
		}
		sort.Strings(versions)
		stamp := m.nowTime().UTC().Format("20060102T150405Z")
		trashDir := filepath.Join(m.pluginsRoot(), ".trash", engine+"-"+stamp+"-"+randomHex(4))
		moves := map[string]string{}
		var moveVersions []string
		for _, v := range versions {
			orig := versionDir(m, engine, v)
			fi, lerr := os.Lstat(orig)
			if lerr != nil {
				if errors.Is(lerr, os.ErrNotExist) {
					if v == old.Active {
						res.Warnings = append(res.Warnings, "active version directory "+orig+" is missing")
					}
					continue
				}
				return wrapErr(configedit.ExitOperational, "remove", lerr, "stat version directory %s", orig)
			}
			if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
				return conflictf("version path %s is not a regular directory", orig)
			}
			moves[orig] = filepath.Join(trashDir, v)
			moveVersions = append(moveVersions, orig)
		}
		sort.Strings(moveVersions)

		var edits []configedit.Edit
		if dropInRemoved {
			edits = append(edits, EditDeleteFile(dropInPath))
		}
		if removeConfig && filepath.Clean(configPath) != filepath.Clean(dropInPath) {
			edits = append(edits, EditDeleteFile(configPath))
		}
		var cs *configedit.ChangeSet
		if len(edits) > 0 {
			svc.IDs = newDefaultResolver(m.Paths)
			var perr error
			cs, perr = svc.PlanWithOptions(ctx, edits, configedit.PlanOptions{})
			if perr != nil {
				return perr
			}
		}

		if req.DryRun {
			res.DryRun = true
			res.Version = old.Active
			res.VersionDir = versionDir(m, engine, old.Active)
			res.Symlink = link
			res.DropInPath = dropInPath
			res.ConfigPath = configPath
			res.ConfigSeeded = old.ConfigSeeded
			res.Message = "dry-run: would remove " + engine + " (" + old.Active + ")"
			if req.Purge {
				res.Message += " and purge engine config"
			}
			res.Plan = &DryRunPlan{
				Engine: engine, Version: old.Active,
				DropInPath: dropInPath, RemoveDropIn: dropInRemoved,
				ConfigPath: configPath, RemoveConfig: removeConfig,
				RootEntry: hasRoot, TrashDir: trashDir, MoveVersions: moveVersions,
			}
			res.Reload = &ReloadOutcome{Skipped: true, Reason: "--dry-run: no changes applied"}
			return nil
		}

		nowStamp := NowStamp(m.Now)
		configAfterExisted := configExists && !req.Purge
		var configAfter []byte
		if configAfterExisted {
			configAfter = configData
		}
		j := &PluginJournal{
			SchemaVersion: PluginJournalSchemaVersion, ID: newTxnID(m.Now), Op: OpRemove,
			State: JournalStateStaged, CreatedAt: nowStamp, UpdatedAt: nowStamp,
			Engine: engine, OldVersion: old.Active, OldPrevious: old.Previous,
			SymlinkPath: link, OldSymlinkTarget: actualTarget, NewSymlinkTarget: "",
			DropInPath: dropInPath, DropInExisted: dropInExists, DropInBefore: dropInData,
			DropInModeBefore: dropInMode, DropInAfterExisted: false,
			DropInRemoved: dropInRemoved, DropInCreated: false,
			ConfigPath: configPath, ConfigExisted: configExists, ConfigBefore: configData,
			ConfigModeBefore: configMode, ConfigAfterExisted: configAfterExisted, ConfigAfter: configAfter,
			Purge: req.Purge, TrashDir: trashDir,
			TrashMoves: moves,
			OldLedger:  copyLedger(old), NewLedger: nil,
		}
		if len(moves) > 0 {
			j.TrashDirs = []string{trashDir}
		}
		if err := writePluginJournal(m.Paths, j); err != nil {
			return err
		}
		journalActive := true
		compensate := func(cause error) error {
			if !journalActive {
				return cause
			}
			svc.IDs = newDefaultResolver(m.Paths)
			if _, rerr := rollbackJournal(ctx, svc, m.Paths, j); rerr != nil {
				return operationalf("remove failed (%v); rollback failed (%v); journal kept at %s for recovery", cause, rerr, m.Paths.PluginJournal())
			}
			journalActive = false
			return cause
		}
		if err := failpoint.Hit("pluginmgr.STAGED"); err != nil {
			return compensate(err)
		}
		var backupID string
		if cs != nil {
			svc.IDs = newDefaultResolver(m.Paths)
			id, aerr := svc.ApplyLocked(ctx, cs, configedit.ApplyOptions{
				Force: true, ActorUID: svc.ActorUID, Command: "plugin remove", SkipPluginReconcile: true,
			})
			if aerr != nil {
				return compensate(aerr)
			}
			backupID = id
		}
		if err := failpoint.Hit("pluginmgr.after-config"); err != nil {
			return compensate(err)
		}
		j.State = JournalStateActivating
		j.ConfigBackupID = backupID
		j.UpdatedAt = NowStamp(m.Now)
		if err := writePluginJournal(m.Paths, j); err != nil {
			return compensate(err)
		}
		if linkExists {
			if err := failpoint.Hit("pluginmgr.before-symlink"); err != nil {
				return compensate(err)
			}
			if err := removeSymlinkIfExists(link, actualTarget); err != nil {
				return compensate(err)
			}
			if err := failpoint.Hit("pluginmgr.after-symlink"); err != nil {
				return compensate(err)
			}
		}
		if len(moves) > 0 {
			trashParent := filepath.Join(m.pluginsRoot(), ".trash")
			if err := m.ensurePrivate(trashParent, 0o700); err != nil {
				return compensate(err)
			}
			if err := m.ensurePrivate(trashDir, 0o700); err != nil {
				return compensate(err)
			}
			for _, orig := range moveVersions {
				dest := moves[orig]
				if err := failpoint.Hit("pluginmgr.before-trash-move"); err != nil {
					return compensate(err)
				}
				if err := os.Rename(orig, dest); err != nil {
					return compensate(wrapErr(configedit.ExitOperational, "remove", err, "move %s to trash", orig))
				}
				_ = syncDir(filepath.Dir(orig))
				_ = syncDir(trashDir)
			}
			if err := failpoint.Hit("pluginmgr.after-trash"); err != nil {
				return compensate(err)
			}
		}
		if err := DeleteLedger(m.Paths, engine); err != nil {
			return compensate(err)
		}
		if err := failpoint.Hit("pluginmgr.after-ledger"); err != nil {
			return compensate(err)
		}
		j.State = JournalStateFinalizing
		j.UpdatedAt = NowStamp(m.Now)
		if err := writePluginJournal(m.Paths, j); err != nil {
			return compensate(err)
		}
		if err := failpoint.Hit("pluginmgr.FINALIZING"); err != nil {
			return compensate(err)
		}
		if err := removePluginJournal(m.Paths); err != nil {
			return compensate(err)
		}
		journalActive = false
		_ = failpoint.Hit("pluginmgr.finalized")

		if len(moves) > 0 && !req.Purge {
			meta := trashMeta{SchemaVersion: 1, Engine: engine, RemovedAt: nowStamp}
			if mb, merr := json.MarshalIndent(meta, "", "  "); merr == nil {
				_ = atomicWriteFile(filepath.Join(trashDir, "trash.json"), append(mb, '\n'), 0o600)
			}
		}

		res.Version = old.Active
		res.VersionDir = versionDir(m, engine, old.Active)
		res.Symlink = link
		res.DropInPath = dropInPath
		res.ConfigPath = configPath
		res.ConfigSeeded = old.ConfigSeeded
		res.Changed = true
		res.Message = "removed " + engine + " (" + old.Active + ")"
		if req.Purge && removeConfig {
			res.Message += " and deleted engine config"
		}
		if hasRoot {
			res.Warnings = append(res.Warnings, "root config entry for "+engine+" remains; use voicego ctl engine remove "+engine)
		}

		reasons := ReloadReasons{SymlinkChanged: true, RootEntry: hasRoot}
		if dropInRemoved {
			reasons.DropInPaths = append(reasons.DropInPaths, dropInPath)
		}
		if removeConfig {
			reasons.ConfigPaths = append(reasons.ConfigPaths, configPath)
		}
		res.Reload = m.reloadIfNeeded(ctx, req.NoReload, reasons)

		if req.Purge && len(moves) > 0 {
			if st := m.readRuntimeState(); st.Present && st.Verified {
				res.Warnings = append(res.Warnings, "trash was cleaned while a daemon is running; retired engine processes may still reference the removed files")
			}
			if err := removeTreeSafely(trashDir); err != nil {
				res.Warnings = append(res.Warnings, "could not clean trash directory: "+err.Error())
			}
			_ = os.Remove(filepath.Join(m.pluginsRoot(), ".trash"))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// cleanupTrash removes deferred trash entries when no verified daemon is
// running. Trash entries are only touched when they carry a valid trash.json
// marker; ambiguous entries are left for manual inspection.
func (m *Manager) readRuntimeState() ctlrt.State {
	procRoot := m.ProcRoot
	if procRoot == "" {
		procRoot = "/proc"
	}
	return ctlrt.ReadState(m.RuntimePath, m.EUID, procRoot)
}

func (m *Manager) cleanupTrash(ctx context.Context) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	trashRoot := filepath.Join(m.pluginsRoot(), ".trash")
	entries, err := os.ReadDir(trashRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if len(entries) == 0 {
		return nil
	}
	if st := m.readRuntimeState(); st.Present && st.Verified {
		return nil // live daemon may still reference retired files
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(trashRoot, e.Name())
		mb, rerr := os.ReadFile(filepath.Join(dir, "trash.json"))
		if rerr != nil {
			continue
		}
		var meta trashMeta
		if json.Unmarshal(mb, &meta) != nil || meta.SchemaVersion != 1 || !validEngineName(meta.Engine) {
			continue
		}
		_ = removeTreeSafely(dir)
	}
	// Remove the trash root only if it became empty.
	if rem, rerr := os.ReadDir(trashRoot); rerr == nil && len(rem) == 0 {
		_ = os.Remove(trashRoot)
	}
	return nil
}
