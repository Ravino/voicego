package pluginmgr

import (
	"context"
	"path/filepath"
	"strings"

	"voicego/internal/configedit"
	"voicego/internal/testutil/failpoint"
)

// RollbackRequest configures a rollback to the previously active version.
type RollbackRequest struct {
	Name         string
	DryRun       bool
	NoReload     bool
	DisableCheck bool
}

// Rollback switches the active plugin version back to the retained previous
// version after verifying its files, operator config compatibility and
// conformance.
func (m *Manager) Rollback(ctx context.Context, req RollbackRequest) (*OperationResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	engine := strings.TrimSpace(req.Name)
	if engine == "" || !validEngineName(engine) {
		return nil, usagef("rollback requires a valid plugin name")
	}
	res := &OperationResult{Action: "rollback", Engine: engine}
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
		if old.Previous == "" {
			return conflictf("plugin %s has no previous version to roll back to", engine)
		}
		if old.Active == "" {
			return conflictf("ledger for %s has no active version", engine)
		}
		if old.Previous == old.Active {
			return conflictf("plugin %s previous version equals active version", engine)
		}
		prev := old.Previous
		if _, serr := ParseSemVer(prev); serr != nil {
			return validationf("ledger previous version %q is invalid: %v", prev, serr)
		}
		link := symlinkPath(m, engine)
		actualTarget, linkExists, serr := readSymlink(link)
		if serr != nil {
			return serr
		}
		if !linkExists {
			return conflictf("activation symlink %s is missing; plugin %s state is broken", link, engine)
		}
		wantAbs := filepath.Clean(filepath.Join(versionDir(m, engine, old.Active), EngineBinaryName(engine)))
		gotAbs := actualTarget
		if !filepath.IsAbs(gotAbs) {
			gotAbs = filepath.Join(filepath.Dir(link), gotAbs)
		}
		if filepath.Clean(gotAbs) != wantAbs {
			return conflictf("activation symlink %s points to %q, not active version %s; plugin state is broken", link, actualTarget, old.Active)
		}
		prevDir := versionDir(m, engine, prev)
		prevManifest, mhash, files, verr := verifyVersionDir(prevDir, engine, prev, "", m.Version)
		if verr != nil {
			return verr
		}
		recPrev := old.Versions[prev]
		if recPrev == nil {
			return validationf("ledger for %s has no metadata for previous version %s", engine, prev)
		}
		if recPrev.ManifestSHA256 != "" && !strings.EqualFold(recPrev.ManifestSHA256, mhash) {
			return validationf("previous version %s manifest digest does not match ledger", prev)
		}
		recActive := old.Versions[old.Active]
		if recActive == nil {
			return validationf("ledger for %s has no metadata for active version %s", engine, old.Active)
		}
		res.Version = prev
		res.PreviousVersion = old.Active
		res.VersionDir = prevDir
		res.Symlink = link
		res.DisplayName = prevManifest.DisplayName

		rootState, rerr := LoadRootState(ctx, m.Root)
		if rerr != nil {
			return rerr
		}
		_, hasRoot := rootState.RootEntries[engine]
		res.RootEntry = hasRoot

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
		var existingData []byte
		cfgExists := false
		if configPath != "" {
			existingData, cfgExists, serr = readFileIfExists(configPath)
			if serr != nil {
				return serr
			}
		}
		if cfgExists {
			if _, verr := ValidateConfigBytes(engine, existingData, prevManifest.ConfigSchemaForHost()); verr != nil {
				return verr
			}
		}
		var template []byte
		// v1 manifests may omit engine_defaults entirely; rollback must not
		// dereference a nil EngineDefaults.
		if prevManifest.EngineDefaults != nil {
			if rel := prevManifest.EngineDefaults.ConfigTemplate; rel != "" {
				tb, terr := readContainedRegular(prevDir, rel)
				if terr != nil {
					if IsCode(terr, configedit.ExitValidation) {
						return terr
					}
					return wrapErr(configedit.ExitOperational, "rollback", terr, "read config template %s", rel)
				}
				template = tb
			}
		}
		var effective []byte
		if cfgExists {
			effective = existingData
		} else if template != nil {
			effective = template
		}
		if req.DryRun {
			res.DryRun = true
			res.Changed = false
			res.ConfigPath = configPath
			res.Plan = &DryRunPlan{
				Engine: engine, Version: prev,
				VersionDir: prevDir, SymlinkTarget: symlinkTargetFor(engine, prev),
				ConfigPath: configPath, RootEntry: hasRoot,
			}
			res.Message = "dry-run: would roll back " + engine + " " + old.Active + " -> " + prev
			res.Reload = &ReloadOutcome{Skipped: true, Reason: "--dry-run: no changes applied"}
			return nil
		}

		providers, perr := installedCatalogProvidersFromState(m, engine, prevManifest, effective)
		if perr != nil {
			return perr
		}
		reqReport, rerr := PreflightRequirementsWithOptions(prevManifest, prevDir, effective, m.Getenv, PreflightOptions{CatalogProviders: providers})
		if reqReport != nil && (len(reqReport.Requirements) > 0 || len(reqReport.Missing) > 0) {
			res.Requirements = reqReport
			res.Warnings = append(res.Warnings, requirementWarnings(reqReport)...)
		}
		if rerr != nil {
			return rerr
		}
		binaryPath := filepath.Join(prevDir, EngineBinaryName(engine))
		if err := m.checkConformance(ctx, binaryPath, engine, effective, m.NoCheck || req.DisableCheck); err != nil {
			return err
		}

		newLedger := copyLedger(old)
		newLedger.Active = prev
		newLedger.Previous = old.Active
		newLedger.Status = LedgerStatusActive
		newRecPrev := copyVersionRecord(recPrev)
		newRecPrev.Files = files
		newLedger.Versions = map[string]*VersionRecord{
			prev:       newRecPrev,
			old.Active: copyVersionRecord(recActive),
		}
		newLedger.ConfigPath = configPath

		j := &PluginJournal{
			SchemaVersion: PluginJournalSchemaVersion, ID: newTxnID(m.Now), Op: OpRollback,
			State: JournalStateStaged, CreatedAt: NowStamp(m.Now), UpdatedAt: NowStamp(m.Now),
			Engine: engine, TargetVersion: prev, OldVersion: old.Active, OldPrevious: old.Previous,
			VersionDir:  prevDir,
			SymlinkPath: link, OldSymlinkTarget: actualTarget,
			NewSymlinkTarget: symlinkTargetFor(engine, prev),
			OldLedger:        copyLedger(old), NewLedger: newLedger,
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
				return operationalf("rollback failed (%v); recovery failed (%v); journal kept at %s for recovery", cause, rerr, m.Paths.PluginJournal())
			}
			journalActive = false
			return cause
		}
		if err := failpoint.Hit("pluginmgr.STAGED"); err != nil {
			return compensate(err)
		}
		j.State = JournalStateActivating
		j.UpdatedAt = NowStamp(m.Now)
		if err := writePluginJournal(m.Paths, j); err != nil {
			return compensate(err)
		}
		if err := failpoint.Hit("pluginmgr.before-symlink"); err != nil {
			return compensate(err)
		}
		if err := setSymlinkAtomic(link, j.NewSymlinkTarget); err != nil {
			return compensate(err)
		}
		if err := failpoint.Hit("pluginmgr.after-symlink"); err != nil {
			return compensate(err)
		}
		if err := SaveLedger(m.Paths, newLedger); err != nil {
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
		pruneVersions(m, engine, prev, old.Active)

		res.Action = "rolled-back"
		res.Changed = true
		res.ConfigPath = configPath
		res.DropInPath = old.DropInPath
		res.Message = "rolled back " + engine + " " + old.Active + " -> " + prev
		res.Reload = m.reloadIfNeeded(ctx, req.NoReload, ReloadReasons{SymlinkChanged: true, RootEntry: hasRoot})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}
