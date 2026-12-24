package pluginmgr

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"voicego/internal/configedit"
	"voicego/internal/hostcompat"
	"voicego/internal/testutil/failpoint"
)

// UpdateRequest configures a plugin update.
type UpdateRequest struct {
	Name          string
	Version       string
	Check         bool
	DryRun        bool
	NoReload      bool
	DisableCheck  bool
	Assets        []string
	AllAssets     bool
	NoAssets      bool
	AssetKind     string
	AssetOptions  map[string]string
	RefreshAssets bool
	Offline       bool
	AllowUnsigned bool
	Yes           bool
	Force         bool
	Interactive   bool
}

func attachAssetResult(res *OperationResult, ar *AssetResult) bool {
	if ar == nil {
		return false
	}
	changed := ar.Changed
	res.Assets = ar.Assets
	res.AssetSeeds = ar.Seeds
	res.AssetSkipped = ar.SeedsSkipped
	if ar.Requirements != nil && res.Requirements == nil {
		res.Requirements = ar.Requirements
	}
	if len(ar.CatalogProviders) > 0 {
		res.CatalogProviders = ar.CatalogProviders
	}
	res.Warnings = append(res.Warnings, ar.Warnings...)
	if ar.Host.OS != "" {
		h := ar.Host
		res.Host = &h
	}
	if ar.Reload != nil && (res.Reload == nil || (!res.Reload.Attempted && ar.Reload.Attempted)) {
		res.Reload = ar.Reload
	}
	for _, a := range ar.Assets {
		switch a.Action {
		case "install", "update", "reinstall", "remove":
			changed = true
		}
	}
	return changed
}

func fillPlanAssetResult(plan *DryRunPlan, ar *AssetResult) {
	if plan == nil || ar == nil {
		return
	}
	plan.Assets = ar.Assets
	plan.AssetSeeds = ar.Seeds
	plan.AssetSkipped = ar.SeedsSkipped
	if ar.Requirements != nil {
		plan.Requirements = ar.Requirements
	}
	if len(ar.CatalogProviders) > 0 {
		plan.CatalogProviders = ar.CatalogProviders
	}
	if ar.Host.OS != "" {
		h := ar.Host
		plan.Host = &h
	}
}

func (m *Manager) runAssetRefreshLocked(ctx context.Context, svc *configedit.Service, engine string, req UpdateRequest, dry bool) (*AssetResult, error) {
	var ids []string
	if len(req.Assets) > 0 {
		ids = append([]string(nil), req.Assets...)
	} else if req.AssetKind != "" {
		al, err := LoadAssetLedger(m.Paths, engine)
		if err != nil {
			return nil, err
		}
		if al != nil {
			for id, e := range al.Assets {
				if e != nil && e.Kind == req.AssetKind {
					ids = append(ids, id)
				}
			}
		}
		sort.Strings(ids)
		if len(ids) == 0 {
			return nil, validationf("no installed assets of kind %q for engine %s", req.AssetKind, engine)
		}
	}
	if len(req.AssetOptions) > 0 {
		// Changing install options reinstalls selected assets. Seeds are
		// explicitly disabled: plugin update never writes runtime config.
		if len(ids) == 0 && !req.AllAssets {
			al, err := LoadAssetLedger(m.Paths, engine)
			if err != nil {
				return nil, err
			}
			if al != nil {
				for id := range al.Assets {
					ids = append(ids, id)
				}
			}
			sort.Strings(ids)
		}
		ireq := AssetInstallRequest{
			Engine: engine, Assets: ids, All: len(ids) == 0 && req.AllAssets,
			InstallOptions: req.AssetOptions, DryRun: dry, Yes: true,
			Offline: req.Offline, AllowUnsigned: req.AllowUnsigned,
			NoReload: req.NoReload, Force: req.Force, NoSeeds: true,
		}
		if len(ids) == 0 && !ireq.All {
			return nil, validationf("no installed assets to reinstall for engine %s", engine)
		}
		return installAssetsLocked(ctx, m, svc, ireq)
	}
	ureq := AssetUpdateRequest{
		Engine: engine, Assets: ids, All: len(ids) == 0,
		DryRun: dry, Check: dry, Yes: true,
		Offline: req.Offline, AllowUnsigned: req.AllowUnsigned,
		NoReload: req.NoReload, Force: req.Force,
	}
	return updateAssetsLocked(ctx, m, svc, ureq)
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
func validateUpdateAssetFlags(req UpdateRequest) error {
	hasSelection := len(req.Assets) > 0 || req.AllAssets || req.AssetKind != "" || len(req.AssetOptions) > 0
	if req.NoAssets && (hasSelection || req.RefreshAssets) {
		return usagef("--no-assets cannot be combined with asset selection options or --refresh-assets")
	}
	if hasSelection && !req.RefreshAssets {
		return usagef("plugin update changes only the engine by default; pass --refresh-assets to change assets")
	}
	if len(req.Assets) > 0 && (req.AllAssets || req.AssetKind != "") {
		return usagef("--asset cannot be combined with --all-assets or --asset-kind")
	}
	if req.AllAssets && req.AssetKind != "" {
		return usagef("--all-assets cannot be combined with --asset-kind")
	}
	if req.RefreshAssets && !req.DryRun && !req.Check && len(req.Assets) == 0 && !req.Yes {
		return usagef("non-interactive asset refresh requires --yes or explicit --asset ids")
	}
	return nil
}

func (m *Manager) Update(ctx context.Context, req UpdateRequest) (*OperationResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateUpdateAssetFlags(req); err != nil {
		return nil, err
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
	target, cv, err := selectCatalogVersion(plugin, key, req.Version, m.Version)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(cv.PluginVersion) != "" && !SameSemVer(cv.PluginVersion, target) {
		return nil, validationf("catalog version %s plugin_version %s is not semver-equivalent", target, cv.PluginVersion)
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
			if req.RefreshAssets {
				dry := req.DryRun || req.Check
				ar, aerr := m.runAssetRefreshLocked(ctx, svc, engine, req, dry)
				if aerr != nil {
					return aerr
				}
				previewChanged := attachAssetResult(res, ar)
				switch {
				case req.DryRun:
					res.DryRun = true
					res.Action = "update"
					res.Version = old.Active
					res.Message = "dry-run: would refresh assets for " + engine
					res.Plan = &DryRunPlan{Engine: engine, Version: old.Active, RootEntry: hasRoot}
					fillPlanAssetResult(res.Plan, ar)
					res.Reload = &ReloadOutcome{Skipped: true, Reason: "--dry-run: no changes applied"}
				case req.Check:
					if previewChanged {
						res.Action = "update-available"
						res.Version = old.Active
						res.Available = true
						res.Changed = false
						res.Message = "asset updates available for " + engine
						res.Reload = &ReloadOutcome{Skipped: true, Reason: "--check: no changes applied"}
					} else {
						res.Action = "up-to-date"
						res.Version = old.Active
						res.Changed = false
						res.Message = engine + " is up to date (" + old.Active + ")"
						res.Reload = &ReloadOutcome{Skipped: true, Reason: "nothing changed"}
					}
				case ar.Changed:
					res.Action = "updated"
					res.Version = old.Active
					res.PreviousVersion = old.Active
					res.Changed = true
					res.Message = "refreshed assets for " + engine
					if res.Reload == nil {
						res.Reload = ar.Reload
						if res.Reload == nil {
							res.Reload = &ReloadOutcome{Skipped: true, Reason: "asset trees changed; no config change"}
						}
					}
				default:
					res.Action = "up-to-date"
					res.Version = old.Active
					res.Changed = false
					res.Message = engine + " is up to date (" + old.Active + ")"
					res.Reload = &ReloadOutcome{Skipped: true, Reason: "nothing changed"}
				}
				return nil
			}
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
			if req.RefreshAssets {
				ar, aerr := m.runAssetRefreshLocked(ctx, svc, engine, req, true)
				if aerr != nil {
					return aerr
				}
				attachAssetResult(res, ar)
			}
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
			if req.RefreshAssets {
				ar, aerr := m.runAssetRefreshLocked(ctx, svc, engine, req, true)
				if aerr != nil {
					return aerr
				}
				attachAssetResult(res, ar)
				fillPlanAssetResult(res.Plan, ar)
			}
			res.Message = "dry-run: would update " + engine + " " + old.Active + " -> " + target
			res.Reload = &ReloadOutcome{Skipped: true, Reason: "--dry-run: no changes applied"}
			return nil
		}

		host, herr := m.hostProfile()
		if herr != nil {
			return herr
		}
		asset, _, awarn, aerr := SelectAssetForHost(cv, host, m.Variant)
		if aerr != nil {
			var se *hostcompat.SelectionError
			if errors.As(aerr, &se) {
				return wrapErr(configedit.ExitValidation, "asset", se, "select asset for %s", se.AssetID)
			}
			return aerr
		}
		res.Warnings = append(res.Warnings, awarn...)
		opts := m.downloadOptions()
		opts.Label = pluginDownloadLabel(engine, "", target)
		bundlePath, hit, derr := DownloadAsset(ctx, *asset, opts)
		if derr != nil {
			return derr
		}
		if hit {
			res.Warnings = append(res.Warnings, "using cached download for "+DescribeAssetShort(asset.SHA256))
		}
		if verr := verifyStagedVersionAsset(host, asset, bundlePath); verr != nil {
			return verr
		}
		var ring *KeyRing
		var ringErr error
		if strings.TrimSpace(plugin.PublisherKey) != "" {
			ring, ringErr = PublisherKeyRing(plugin.PublisherKey)
		} else {
			ring, ringErr = m.localTrustRing()
		}
		if ringErr != nil {
			return ringErr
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
		if strings.TrimSpace(cv.PluginVersion) != "" && !SameSemVer(cv.PluginVersion, vb.Manifest.PluginVersion) {
			return validationf("catalog version %s plugin_version %s does not match bundle manifest version %s", target, cv.PluginVersion, vb.Manifest.PluginVersion)
		}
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
		providers, perr := installedCatalogProvidersFromState(m, engine, vb.Manifest, effectiveConfig)
		if perr != nil {
			return perr
		}
		reqReport, rerr := PreflightRequirementsWithOptions(vb.Manifest, dirUsed, effectiveConfig, m.Getenv, PreflightOptions{CatalogProviders: providers})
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
		if req.RefreshAssets {
			ar, aerr := m.runAssetRefreshLocked(ctx, svc, engine, req, false)
			if aerr != nil {
				return m.rollbackPluginAfterAssetFailure(ctx, svc, j, req.NoReload,
					operationalf("plugin %s update to %s failed during asset refresh: %v", engine, target, aerr))
			}
			attachAssetResult(res, ar)
			if ar.Changed {
				res.Changed = true
			}
			if ar.Reload != nil && (res.Reload == nil || (!res.Reload.Attempted && ar.Reload.Attempted)) {
				res.Reload = ar.Reload
			}
		}
		pruneVersions(m, engine, target, old.Active)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}
