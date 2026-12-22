package pluginmgr

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"voicego/internal/configedit"
	"voicego/internal/testutil/failpoint"
)

// UpdateRequest configures a plugin update.
type UpdateRequest struct {
	Name         string
	Version      string
	Check        bool
	DryRun       bool
	NoReload     bool
	DisableCheck bool
}

func copyVersionRecord(v *VersionRecord) *VersionRecord {
	if v == nil {
		return nil
	}
	b, _ := json.Marshal(v)
	var out VersionRecord
	_ = json.Unmarshal(b, &out)
	if out.Files == nil {
		out.Files = map[string]string{}
	}
	return &out
}

func compareVersions(a, b string) (int, error) {
	pa, err := ParseSemVer(a)
	if err != nil {
		return 0, validationf("invalid active version %q: %v", a, err)
	}
	pb, err := ParseSemVer(b)
	if err != nil {
		return 0, validationf("invalid target version %q: %v", b, err)
	}
	return CompareSemVer(pa, pb), nil
}

func findCatalogPlugin(c *Catalog, name, engine string) (string, *CatalogPlugin, bool) {
	if c == nil {
		return "", nil, false
	}
	if engine != "" {
		if k, p, ok := c.LookupPlugin(engine); ok {
			return k, p, true
		}
	}
	if name != "" {
		if k, p, ok := c.LookupPlugin(name); ok {
			return k, p, true
		}
	}
	for k := range c.Plugins {
		p := c.Plugins[k]
		if strings.EqualFold(k, engine) || strings.EqualFold(p.Engine, engine) {
			cp := p
			return k, &cp, true
		}
	}
	return "", nil, false
}

func (m *Manager) resolveUpdatePlugin(ctx context.Context, name string) (string, string, *Catalog, *IndexResult, bool, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", "", nil, nil, false, usagef("update requires a plugin name")
	}
	engine := name
	_, has, lerr := LoadLedger(m.Paths, engine)
	if lerr != nil {
		has = false
	}
	idx, err := m.LoadCatalog(ctx)
	if err != nil {
		return "", "", nil, nil, false, err
	}
	if !has {
		// Try resolving a display name through the catalog.
		key, p, ok := idx.Catalog.LookupPlugin(name)
		if ok {
			if p.Engine != "" {
				engine = p.Engine
			} else {
				engine = key
			}
			if _, h2, e2 := LoadLedger(m.Paths, engine); e2 == nil && h2 {
				has = true
			}
		}
	}
	if !has {
		return "", "", nil, nil, false, conflictf("plugin %q is not installed", name)
	}
	return engine, name, idx.Catalog, idx, has, nil
}

func readTemplateFromDir(vb *VerifiedBundle, dir string) ([]byte, []string, error) {
	rel := vb.TemplateRelPath()
	if rel == "" {
		return nil, nil, nil
	}
	data, err := readContainedRegular(dir, rel)
	if err != nil {
		if IsCode(err, configedit.ExitValidation) {
			return nil, nil, err
		}
		return nil, nil, wrapErr(configedit.ExitOperational, "update", err, "read config template %s", rel)
	}
	warns, verr := ValidateTemplate(vb.Manifest.Engine, vb, data)
	if verr != nil {
		return nil, warns, verr
	}
	return data, warns, nil
}

// Update updates one installed plugin to the newest compatible catalog version
// or an explicitly requested version.
func (m *Manager) Update(ctx context.Context, req UpdateRequest) (*OperationResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	engine, requestedName, cat, idx, _, err := m.resolveUpdatePlugin(ctx, req.Name)
	if err != nil {
		return nil, err
	}
	res := &OperationResult{Action: "update", Engine: engine}
	res.Warnings = append(res.Warnings, idx.Warnings...)
	if idx.FromCache {
		res.Warnings = append(res.Warnings, "catalog loaded from offline cache")
	}
	key, plugin, ok := findCatalogPlugin(cat, requestedName, engine)
	if !ok {
		return nil, validationf("plugin %s was not found in the catalog", engine)
	}
	cv, err := plugin.SelectVersion(key, req.Version, m.Version)
	if err != nil {
		return nil, err
	}
	// SelectVersion returns the map value; resolve the canonical version key.
	target := req.Version
	if target == "" {
		vers := plugin.CompatibleVersions(m.Version)
		if len(vers) == 0 {
			return nil, validationf("plugin %s has no version compatible with this voicego build", engine)
		}
		target = vers[0]
		cp := plugin.Versions[target]
		cv = &cp
	}
	if cv.PluginVersion != "" && !SameSemVer(cv.PluginVersion, target) {
		// Catalog stores the version key; prefer the explicit plugin_version
		// only if it is semver-equivalent.
		if _, serr := ParseSemVer(cv.PluginVersion); serr == nil {
			target = cv.PluginVersion
		}
	}
	if _, serr := ParseSemVer(target); serr != nil {
		return nil, validationf("catalog version %q is not valid semver", target)
	}

	err = m.withLock(ctx, func(svc *configedit.Service, rec *ReconcileResult) error {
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
		if old.Active == "" {
			return conflictf("ledger for %s has no active version", engine)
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
		rootState, rerr := LoadRootState(ctx, m.Root)
		if rerr != nil {
			return rerr
		}
		_, hasRoot := rootState.RootEntries[engine]
		res.RootEntry = hasRoot

		cmp, cerr := compareVersions(target, old.Active)
		if cerr != nil {
			return cerr
		}
		if req.Version == "" && cmp < 0 {
			res.Warnings = append(res.Warnings, "catalog newest compatible version "+target+" is older than installed "+old.Active)
			cmp = 0
		}
		if cmp == 0 {
			res.Action = "up-to-date"
			res.Version = old.Active
			res.Changed = false
			res.Message = engine + " is up to date (" + old.Active + ")"
			res.Reload = &ReloadOutcome{Skipped: true, Reason: "nothing changed"}
			return nil
		}
		if cmp < 0 {
			res.Warnings = append(res.Warnings, "explicit downgrade from "+old.Active+" to "+target)
		}
		if req.Check {
			res.Action = "update-available"
			res.Version = target
			res.PreviousVersion = old.Active
			res.Available = true
			res.Changed = false
			res.Message = "update available: " + old.Active + " -> " + target
			res.Reload = &ReloadOutcome{Skipped: true, Reason: "--check: no changes applied"}
			return nil
		}
		if req.DryRun {
			res.DryRun = true
			res.Version = target
			res.PreviousVersion = old.Active
			res.Changed = false
			res.VersionDir = versionDir(m, engine, target)
			res.Symlink = link
			res.Plan = &DryRunPlan{
				Engine: engine, Version: target,
				VersionDir: res.VersionDir, SymlinkTarget: symlinkTargetFor(engine, target),
				RootEntry: hasRoot,
			}
			res.Message = "dry-run: would update " + engine + " " + old.Active + " -> " + target
			res.Reload = &ReloadOutcome{Skipped: true, Reason: "--dry-run: no changes applied"}
			return nil
		}

		asset, awarn, aerr := SelectAsset(cv, runtime.GOOS, runtime.GOARCH, m.Variant)
		if aerr != nil {
			return aerr
		}
		res.Warnings = append(res.Warnings, awarn...)
		bundlePath, hit, derr := DownloadAsset(ctx, *asset, m.downloadOptions())
		if derr != nil {
			return derr
		}
		if hit {
			res.Warnings = append(res.Warnings, "using cached download for "+DescribeAssetShort(asset.SHA256))
		}
		var ring *KeyRing
		if strings.TrimSpace(plugin.PublisherKey) != "" {
			ring, err = PublisherKeyRing(plugin.PublisherKey)
		} else {
			ring, err = m.localTrustRing()
		}
		if err != nil {
			return err
		}
		vb, ierr := InspectBundle(bundlePath, ring, m.AllowUnsigned, m.Version)
		if ierr != nil {
			return ierr
		}
		res.Warnings = append(res.Warnings, vb.Warnings...)
		wantEngine := plugin.Engine
		if wantEngine == "" {
			wantEngine = key
		}
		if vb.Manifest.Engine != wantEngine {
			return validationf("catalog plugin %s provides engine %q but bundle declares engine %q", key, wantEngine, vb.Manifest.Engine)
		}
		if !SameSemVer(vb.Manifest.PluginVersion, target) {
			return validationf("catalog version %s does not match bundle manifest version %s", target, vb.Manifest.PluginVersion)
		}
		target = vb.Manifest.PluginVersion
		source := LedgerSource{URL: asset.URL, SHA256: asset.SHA256, Size: asset.Size, Repo: plugin.SourceRepo, Variant: asset.Variant}
		res.Sources = &ResolvedSource{
			Kind: "catalog", URL: asset.URL, SHA256: asset.SHA256, Size: asset.Size,
			Cached: hit, SHA256Sig: vb.SignatureKeyID,
		}
		res.DisplayName = vb.Manifest.DisplayName
		nowStamp := NowStamp(m.Now)
		targetDir := versionDir(m, engine, target)
		reused := false
		stagingDir := ""
		dirUsed := ""
		var versionRec *VersionRecord

		if fi, lerr := os.Lstat(targetDir); lerr == nil {
			if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
				return conflictf("version path %s exists and is not a directory", targetDir)
			}
			_, mhash, files, verr := verifyVersionDir(targetDir, engine, target, vb.ManifestSHA256, m.Version)
			if verr != nil {
				return conflictf("existing version directory %s does not match bundle: %v", targetDir, verr)
			}
			reused = true
			dirUsed = targetDir
			if existing := old.Versions[target]; existing != nil {
				versionRec = copyVersionRecord(existing)
			} else {
				versionRec, err = versionRecordFromStaged(vb, targetDir, asset, plugin.SourceRepo, source, nowStamp)
				if err != nil {
					return err
				}
			}
			versionRec.Files = files
			versionRec.ManifestSHA256 = mhash
			versionRec.Signed = vb.Signed
			if vb.SignatureKeyID != "" {
				versionRec.KeyID = vb.SignatureKeyID
			}
		} else if !errors.Is(lerr, os.ErrNotExist) {
			return wrapErr(configedit.ExitOperational, "update", lerr, "stat version directory %s", targetDir)
		} else {
			stagingDir, err = stageBundle(m, vb)
			if err != nil {
				return err
			}
			defer func() {
				if stagingDir != "" {
					if _, e := os.Lstat(stagingDir); e == nil {
						_ = removeTreeSafely(stagingDir)
					}
				}
			}()
			dirUsed = stagingDir
			versionRec, err = versionRecordFromStaged(vb, stagingDir, asset, plugin.SourceRepo, source, nowStamp)
			if err != nil {
				return err
			}
		}
		template, tplWarnings, terr := readTemplateFromDir(vb, dirUsed)
		if terr != nil {
			return terr
		}
		res.Warnings = append(res.Warnings, tplWarnings...)

		// Existing engine config is preserved across updates, but must remain
		// valid under the new plugin's config schema.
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
			existingData, cfgExists, err = readFileIfExists(configPath)
			if err != nil {
				return err
			}
		}
		if cfgExists {
			if _, verr := ValidateConfigBytes(engine, existingData, vb.Manifest.ConfigSchemaForHost()); verr != nil {
				return verr
			}
		}
		effectiveConfig := confConfigData(existingData, template)
		reqReport, rerr := PreflightRequirements(vb.Manifest, dirUsed, effectiveConfig, m.Getenv)
		if reqReport != nil && (len(reqReport.Requirements) > 0 || len(reqReport.Missing) > 0) {
			res.Requirements = reqReport
			res.Warnings = append(res.Warnings, requirementWarnings(reqReport)...)
		}
		if rerr != nil {
			return rerr
		}
		binaryPath := filepath.Join(dirUsed, EngineBinaryName(engine))
		if err := m.checkConformance(ctx, binaryPath, engine, effectiveConfig, m.NoCheck || req.DisableCheck); err != nil {
			return err
		}

		recOld := old.Versions[old.Active]
		if recOld == nil {
			return validationf("ledger for %s is missing metadata for active version %s", engine, old.Active)
		}
		newLedger := copyLedger(old)
		newLedger.Active = target
		newLedger.Previous = old.Active
		newLedger.Status = LedgerStatusActive
		newVersions := map[string]*VersionRecord{target: versionRec}
		if old.Active != target {
			newVersions[old.Active] = copyVersionRecord(recOld)
		}
		newLedger.Versions = newVersions
		newLedger.ConfigPath = configPath
		if configPath != "" && cfgExists {
			newLedger.ConfigSHA256AtInstall = hashBytes(existingData)
		}

		j := &PluginJournal{
			SchemaVersion: PluginJournalSchemaVersion, ID: newTxnID(m.Now), Op: OpUpdate,
			State: JournalStateStaged, CreatedAt: nowStamp, UpdatedAt: nowStamp,
			Engine: engine, TargetVersion: target, OldVersion: old.Active, OldPrevious: old.Previous,
			StagingDir: stagingDir, VersionDir: targetDir,
			SymlinkPath: link, OldSymlinkTarget: actualTarget,
			NewSymlinkTarget: symlinkTargetFor(engine, target),
			OldLedger:        copyLedger(old), NewLedger: newLedger,
			VersionDirCreated: !reused,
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
				return operationalf("update failed (%v); rollback failed (%v); journal kept at %s for recovery", cause, rerr, m.Paths.PluginJournal())
			}
			journalActive = false
			return cause
		}
		if err := failpoint.Hit("pluginmgr.STAGED"); err != nil {
			return compensate(err)
		}
		if !reused {
			engineDir := filepath.Join(m.pluginsRoot(), engine)
			if err := os.MkdirAll(engineDir, 0o755); err != nil {
				return compensate(wrapErr(configedit.ExitOperational, "update", err, "create engine directory"))
			}
			if err := os.Chmod(engineDir, 0o755); err != nil {
				return compensate(wrapErr(configedit.ExitOperational, "update", err, "chmod engine directory"))
			}
			if err := os.Rename(stagingDir, targetDir); err != nil {
				return compensate(wrapErr(configedit.ExitOperational, "update", err, "commit version directory %s", targetDir))
			}
			stagingDir = ""
			if err := syncDir(engineDir); err != nil {
				return compensate(err)
			}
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
		pruneVersions(m, engine, target, old.Active)

		res.Action = "updated"
		if cmp < 0 {
			res.Action = "downgraded"
		}
		res.Version = target
		res.PreviousVersion = old.Active
		res.Changed = true
		res.VersionDir = targetDir
		res.Symlink = link
		res.ConfigPath = configPath
		res.DropInPath = old.DropInPath
		res.ConfigSeeded = old.ConfigSeeded
		res.Message = "updated " + engine + " " + old.Active + " -> " + target
		if cmp < 0 {
			res.Message = "downgraded " + engine + " " + old.Active + " -> " + target
		}
		res.Reload = m.reloadIfNeeded(ctx, req.NoReload, ReloadReasons{SymlinkChanged: true, RootEntry: hasRoot})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}
