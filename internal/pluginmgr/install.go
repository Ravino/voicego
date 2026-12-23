package pluginmgr

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"voicego/internal/configedit"
	"voicego/internal/testutil/failpoint"
)

// InstallRequest configures a plugin install.
type InstallRequest struct {
	Name          string
	File          string
	Version       string
	NoReload      bool
	AllowUnsigned bool
	DryRun        bool
	DisableCheck  bool
	Models        []string
	AllModels     bool
	NoModels      bool
	Yes           bool
	Interactive   bool
	ConfirmModels func(*InstallModelPlan) error
}

// DryRunPlan describes changes a dry-run would make.
type DryRunPlan struct {
	Engine        string            `json:"engine"`
	Version       string            `json:"version,omitempty"`
	VersionDir    string            `json:"version_dir,omitempty"`
	SymlinkTarget string            `json:"symlink_target,omitempty"`
	DropInPath    string            `json:"dropin_path,omitempty"`
	DropInContent string            `json:"dropin_content,omitempty"`
	ConfigPath    string            `json:"config_path,omitempty"`
	ConfigSeed    bool              `json:"config_seed,omitempty"`
	RootEntry     bool              `json:"root_entry,omitempty"`
	RemoveDropIn  bool              `json:"remove_dropin,omitempty"`
	RemoveConfig  bool              `json:"remove_config,omitempty"`
	TrashDir      string            `json:"trash_dir,omitempty"`
	MoveVersions  []string          `json:"move_versions,omitempty"`
	Models        *InstallModelPlan `json:"models,omitempty"`
}

// OperationResult is the JSON result of install/update/remove/rollback.
type OperationResult struct {
	Action          string             `json:"action"`
	Engine          string             `json:"engine"`
	DisplayName     string             `json:"display_name,omitempty"`
	Version         string             `json:"version,omitempty"`
	PreviousVersion string             `json:"previous_version,omitempty"`
	Changed         bool               `json:"changed"`
	DryRun          bool               `json:"dry_run,omitempty"`
	Available       bool               `json:"available,omitempty"`
	VersionDir      string             `json:"version_dir,omitempty"`
	Symlink         string             `json:"symlink,omitempty"`
	DropInPath      string             `json:"dropin_path,omitempty"`
	ConfigPath      string             `json:"config_path,omitempty"`
	ConfigSeeded    bool               `json:"config_seeded,omitempty"`
	RootEntry       bool               `json:"root_entry,omitempty"`
	Message         string             `json:"message,omitempty"`
	Warnings        []string           `json:"warnings,omitempty"`
	Requirements    *RequirementReport `json:"requirements,omitempty"`
	Reload          *ReloadOutcome     `json:"reload,omitempty"`
	Recovery        []RecoveryEvent    `json:"recovery,omitempty"`
	Plan            *DryRunPlan        `json:"plan,omitempty"`
	Sources         *ResolvedSource    `json:"source,omitempty"`
	ModelsPath      string             `json:"models_path,omitempty"`
	Models          []InstalledModel   `json:"models,omitempty"`
}

// ResolvedSource records where an install/update bundle came from.
type ResolvedSource struct {
	Kind      string `json:"kind"` // catalog | local-file
	URL       string `json:"url,omitempty"`
	LocalFile string `json:"local_file,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
	Size      int64  `json:"size,omitempty"`
	Cached    bool   `json:"cached,omitempty"`
	SHA256Sig string `json:"signed_key_id,omitempty"`
}

type resolvedBundle struct {
	Bundle      *VerifiedBundle
	Asset       *CatalogAsset
	Source      LedgerSource
	Resolved    ResolvedSource
	Version     string
	CatalogName string
	DisplayName string
	Warnings    []string
	PluginKey   string
	Plugin      *CatalogPlugin
	CatalogVer  *CatalogVersion
	CatalogRes  *IndexResult
	FileSHA256  string
	FileSize    int64
	CatalogKey  string
	ModelTrust  ModelTrust
	CatalogOnly bool
}

func (m *Manager) resolveInstallBundle(ctx context.Context, req InstallRequest) (*resolvedBundle, error) {
	name, file, version, allowUnsigned := req.Name, req.File, req.Version, req.AllowUnsigned
	res := &resolvedBundle{}
	if file != "" {
		if name != "" {
			return nil, usagef("install accepts either a plugin name or --file, not both")
		}
		abs, err := filepath.Abs(file)
		if err != nil {
			return nil, wrapErr(configedit.ExitOperational, "install", err, "resolve bundle path")
		}
		fi, err := os.Lstat(abs)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, operationalf("bundle file %s does not exist", abs)
			}
			return nil, wrapErr(configedit.ExitOperational, "install", err, "stat bundle %s", abs)
		}
		if !fi.Mode().IsRegular() {
			return nil, validationf("bundle %s is not a regular file", abs)
		}
		ring, err := m.localTrustRing()
		if err != nil {
			return nil, err
		}
		vb, err := InspectBundle(abs, ring, m.AllowUnsigned || allowUnsigned, m.Version)
		if err != nil {
			return nil, err
		}
		if version != "" && !SameSemVer(version, vb.Manifest.PluginVersion) {
			return nil, validationf("bundle version %s does not match requested version %s", vb.Manifest.PluginVersion, version)
		}
		sum, _, herr := fileSHA256Hex(abs)
		if herr != nil {
			return nil, wrapErr(configedit.ExitOperational, "install", herr, "hash bundle %s", abs)
		}
		if _, merr := selectCatalogModels(nil, req); merr != nil {
			return nil, merr
		}
		res.Bundle = vb
		res.Version = vb.Manifest.PluginVersion
		res.Source = LedgerSource{LocalFile: abs, SHA256: sum, Size: fi.Size()}
		res.Resolved = ResolvedSource{Kind: "local-file", LocalFile: abs, SHA256: sum, Size: fi.Size()}
		res.DisplayName = vb.Manifest.DisplayName
		res.Warnings = append(res.Warnings, vb.Warnings...)
		return res, nil
	}
	if strings.TrimSpace(name) == "" {
		return nil, usagef("install requires a plugin name or --file PATH")
	}
	idx, err := m.LoadCatalog(ctx)
	if err != nil {
		return nil, err
	}
	res.CatalogRes = idx
	res.Warnings = append(res.Warnings, idx.Warnings...)
	if idx.FromCache {
		res.Warnings = append(res.Warnings, "catalog loaded from offline cache")
	}
	if idx.Unsigned {
		res.Warnings = append(res.Warnings, "catalog is unsigned")
	}
	key, p, ok := idx.Catalog.LookupPlugin(name)
	if !ok {
		return nil, validationf("plugin %q was not found in the catalog", name)
	}
	target, cv, err := selectCatalogVersion(p, key, version, m.Version)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(cv.PluginVersion) != "" && !SameSemVer(cv.PluginVersion, target) {
		return nil, validationf("catalog version %s plugin_version %s is not semver-equivalent", target, cv.PluginVersion)
	}
	selectedModels, err := selectCatalogModels(cv, req)
	if err != nil {
		return nil, err
	}
	if len(selectedModels) > 0 {
		// Capture the download trust proof when available, but do not refuse
		// unsigned catalogs here: selections that are already installed need
		// no download and must remain reinstallable offline. The download gate
		// below requires a valid proof only when a selection actually needs
		// download.
		if modelTrust, terr := idx.ModelTrust(); terr == nil {
			res.CatalogKey = modelTrust.KeyID()
			res.ModelTrust = modelTrust
		} else if idx.verified && strings.TrimSpace(idx.SignedKeyID) != "" {
			res.CatalogKey = idx.SignedKeyID
		}
	} else if idx.verified && strings.TrimSpace(idx.SignedKeyID) != "" {
		res.CatalogKey = idx.SignedKeyID
	}
	asset, awarn, err := SelectAsset(cv, runtime.GOOS, runtime.GOARCH, m.Variant)
	if err != nil {
		return nil, err
	}
	res.Warnings = append(res.Warnings, awarn...)
	if req.DryRun {
		res.CatalogOnly = true
		res.Asset = asset
		res.Version = target
		res.PluginKey = key
		res.Plugin = p
		res.CatalogVer = cv
		res.CatalogName = p.DisplayName
		if p.Engine != "" {
			res.PluginKey = p.Engine
		}
		res.Source = LedgerSource{
			URL: asset.URL, SHA256: asset.SHA256, Size: asset.Size,
			Repo: p.SourceRepo, Variant: asset.Variant,
		}
		res.Resolved = ResolvedSource{
			Kind: "catalog", URL: asset.URL, SHA256: asset.SHA256, Size: asset.Size,
		}
		res.DisplayName = p.DisplayName
		return res, nil
	}
	path, hit, err := DownloadAsset(ctx, *asset, m.downloadOptions())
	if err != nil {
		return nil, err
	}
	if hit {
		res.Warnings = append(res.Warnings, "using cached download for "+DescribeAssetShort(asset.SHA256))
	}
	var ring *KeyRing
	if strings.TrimSpace(p.PublisherKey) != "" {
		ring, err = PublisherKeyRing(p.PublisherKey)
	} else {
		ring, err = m.localTrustRing()
	}
	if err != nil {
		return nil, err
	}
	vb, err := InspectBundle(path, ring, m.AllowUnsigned || allowUnsigned, m.Version)
	if err != nil {
		return nil, err
	}
	wantEngine := p.Engine
	if wantEngine == "" {
		wantEngine = key
	}
	if vb.Manifest.Engine != wantEngine {
		return nil, validationf("catalog plugin %s provides engine %q but bundle declares engine %q", key, wantEngine, vb.Manifest.Engine)
	}
	if !SameSemVer(target, vb.Manifest.PluginVersion) {
		return nil, validationf("catalog version %s does not match bundle manifest version %s", target, vb.Manifest.PluginVersion)
	}
	if strings.TrimSpace(cv.PluginVersion) != "" && !SameSemVer(cv.PluginVersion, vb.Manifest.PluginVersion) {
		return nil, validationf("catalog version %s plugin_version %s does not match bundle manifest version %s", target, cv.PluginVersion, vb.Manifest.PluginVersion)
	}
	res.Bundle = vb
	res.Asset = asset
	res.Version = target
	res.PluginKey = key
	res.Plugin = p
	res.CatalogVer = cv
	res.CatalogName = p.DisplayName
	if p.Engine != "" {
		res.PluginKey = p.Engine
	}
	res.Source = LedgerSource{
		URL: asset.URL, SHA256: asset.SHA256, Size: asset.Size,
		Repo: p.SourceRepo, Variant: asset.Variant,
	}
	res.Resolved = ResolvedSource{
		Kind: "catalog", URL: asset.URL, SHA256: asset.SHA256, Size: asset.Size,
		Cached: hit, SHA256Sig: vb.SignatureKeyID,
	}
	res.DisplayName = vb.Manifest.DisplayName
	res.Warnings = append(res.Warnings, vb.Warnings...)
	return res, nil
}

func versionRecordFromStaged(vb *VerifiedBundle, stagedDir string, asset *CatalogAsset, repo string, source LedgerSource, nowStamp string) (*VersionRecord, error) {
	var a *CatalogAsset
	if asset != nil {
		cp := *asset
		a = &cp
	}
	vr := versionRecordFromBundle(vb, a, repo, source)
	vr.InstalledAt = nowStamp
	files := vr.Files
	if files == nil {
		files = map[string]string{}
	}
	// Include the signature bytes in the recorded file table when present.
	sigPath := filepath.Join(stagedDir, archiveSignatureName)
	if sum, exists, err := fileSHA256Hex(sigPath); err != nil {
		return nil, err
	} else if exists {
		files[archiveSignatureName] = "sha256:" + sum
	}
	if fi, err := os.Lstat(filepath.Join(stagedDir, archiveManifestName)); err == nil && fi.Mode().IsRegular() {
		files[archiveManifestName] = "sha256:" + vb.ManifestSHA256
	}
	vr.Files = files
	return vr, nil
}

func diagnosticsHaveErrors(ds []configedit.Diagnostic) (bool, []string) {
	var errs []string
	for _, d := range ds {
		if d.Severity == configedit.SeverityError {
			msg := d.Message
			if d.Path != "" {
				msg = d.Path + ": " + msg
			}
			errs = append(errs, msg)
		}
	}
	return len(errs) > 0, errs
}

func (m *Manager) checkDryRunConflicts(engine string, rootEntry bool) (*RootConfigState, string, error) {
	if _, has, err := LoadLedger(m.Paths, engine); err != nil {
		return nil, "", err
	} else if has {
		return nil, "", conflictf("plugin %s is already installed; use `voicego plugin update %s`", engine, engine)
	}
	link := symlinkPath(m, engine)
	if _, err := os.Lstat(link); err == nil {
		return nil, "", conflictf("unmanaged activation path %s already exists; refusing to overwrite", link)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, "", operationalf("stat %s: %v", link, err)
	}
	state, err := LoadRootState(context.Background(), m.Root)
	if err != nil {
		return nil, "", err
	}
	if !rootEntry {
		dp := PluginDropInPath(m.Paths, engine)
		if exists, _, _, err := dropInOwnershipMatches(dp, nil); err != nil {
			return nil, "", err
		} else if exists {
			return nil, "", conflictf("drop-in %s already exists and is not managed by a plugin ledger", dp)
		}
	}
	return state, "", nil
}

// Install verifies, stages and transactionally installs a plugin bundle.
func (m *Manager) Install(ctx context.Context, req InstallRequest) (*OperationResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req.File != "" && req.Name != "" {
		return nil, usagef("install accepts either a plugin name or --file, not both")
	}
	if req.File == "" && strings.TrimSpace(req.Name) == "" {
		return nil, usagef("install requires a plugin name or --file PATH")
	}
	var res *OperationResult
	err := m.withLock(ctx, func(svc *configedit.Service, rec *ReconcileResult) error {
		rb, err := m.resolveInstallBundle(ctx, req)
		if err != nil {
			return err
		}
		r, err := m.installLocked(ctx, svc, req, rb, rec)
		if err != nil {
			return err
		}
		res = r
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (rb *resolvedBundle) engineName() string {
	if rb == nil {
		return ""
	}
	if rb.Bundle != nil && rb.Bundle.Manifest != nil {
		return rb.Bundle.Manifest.Engine
	}
	if rb.Plugin != nil && strings.TrimSpace(rb.Plugin.Engine) != "" {
		return rb.Plugin.Engine
	}
	return rb.PluginKey
}

func (rb *resolvedBundle) pluginVersion() string {
	if rb == nil {
		return ""
	}
	if rb.Bundle != nil && rb.Bundle.Manifest != nil && rb.Bundle.Manifest.PluginVersion != "" {
		return rb.Bundle.Manifest.PluginVersion
	}
	if rb.CatalogVer != nil && strings.TrimSpace(rb.CatalogVer.PluginVersion) != "" {
		return rb.CatalogVer.PluginVersion
	}
	return rb.Version
}

func (m *Manager) installLocked(ctx context.Context, svc *configedit.Service, req InstallRequest, rb *resolvedBundle, rec *ReconcileResult) (*OperationResult, error) {
	vb := rb.Bundle
	engine := rb.engineName()
	if !validEngineName(engine) {
		return nil, validationf("invalid engine name %q", engine)
	}
	if vb == nil && !rb.CatalogOnly {
		return nil, validationf("install bundle for %s was not resolved", engine)
	}
	version := rb.Version
	nowStamp := NowStamp(m.Now)
	res := &OperationResult{
		Action: "install", Engine: engine, DisplayName: rb.DisplayName,
		Version: version, Symlink: symlinkPath(m, engine),
		VersionDir: versionDir(m, engine, version),
		Warnings:   append([]string(nil), rb.Warnings...),
		Sources:    &rb.Resolved,
	}
	if vb != nil {
		res.Sources.SHA256Sig = vb.SignatureKeyID
	}
	if rec != nil {
		res.Recovery = append(res.Recovery, rec.Events...)
	}

	// Determine whether a root entry governs this engine before any write.
	preState, err := LoadRootState(ctx, m.Root)
	if err != nil {
		return nil, err
	}
	_, hasRoot := preState.RootEntries[engine]
	res.RootEntry = hasRoot

	if req.DryRun {
		_, _, cerr := m.checkDryRunConflicts(engine, hasRoot)
		if cerr != nil {
			return nil, cerr
		}
		plan := &DryRunPlan{
			Engine: engine, Version: version, VersionDir: res.VersionDir,
			SymlinkTarget: symlinkTargetFor(engine, version), RootEntry: hasRoot,
		}
		var cfgData []byte
		cfgExists := false
		if hasRoot {
			e := preState.RootEntries[engine]
			plan.ConfigPath = e.Config
			if !e.Enabled {
				res.Warnings = append(res.Warnings, "root config entry for "+engine+" is disabled; installation will not run until it is enabled")
			}
			res.Warnings = append(res.Warnings, "root config entry governs "+engine+"; no drop-in will be created")
		} else {
			plan.DropInPath = PluginDropInPath(m.Paths, engine)
			cfgPath := m.Paths.EngineConfigPath(engine)
			var rerr error
			cfgData, cfgExists, rerr = readFileIfExists(cfgPath)
			if rerr != nil {
				return nil, wrapErr(configedit.ExitOperational, "install", rerr, "read engine config")
			}
			seed := false
			if !cfgExists {
				if vb != nil {
					seed = vb.TemplateRelPath() != ""
				} else if rb.CatalogVer != nil && len(rb.CatalogVer.ConfigSchema) > 0 {
					seed = true
				}
			}
			if seed {
				plan.ConfigPath = cfgPath
				plan.ConfigSeed = true
			} else if cfgExists {
				plan.ConfigPath = cfgPath
			}
			loadMode := "eager"
			if vb != nil && vb.Manifest.EngineDefaults != nil && vb.Manifest.EngineDefaults.Load != "" {
				loadMode = vb.Manifest.EngineDefaults.Load
			}
			cfgRef := ""
			if plan.ConfigPath != "" && (cfgExists || seed) {
				cfgRef = plan.ConfigPath
			}
			plan.DropInContent = string(DropInContent(engine, loadMode, cfgRef))
		}
		var cv *CatalogVersion
		if rb.CatalogVer != nil {
			cv = rb.CatalogVer
		}
		var manifest *Manifest
		if vb != nil {
			manifest = vb.Manifest
		}
		modelsPath := ""
		if cv != nil && len(cv.ModelAssets) > 0 || req.NoModels || req.AllModels || len(req.Models) > 0 {
			mp, _, merr := resolveEffectiveModelsPath(cfgData, cfgExists, manifest, cv, m.Getenv)
			if merr != nil {
				return nil, merr
			}
			modelsPath = mp
		}
		if cv == nil && (req.AllModels || len(req.Models) > 0 || req.NoModels) {
			if _, merr := selectCatalogModels(nil, req); merr != nil {
				return nil, merr
			}
		}
		if cv != nil && len(cv.ModelAssets) > 0 {
			ledger, lerr := LoadModelLedger(m.Paths, engine)
			if lerr != nil {
				return nil, lerr
			}
			mplan, msel, merr := buildModelPlan(cv, rb.CatalogKey, version, modelsPath, ledger, req, engine, rb.pluginVersion(), m.Variant)
			if merr != nil {
				return nil, merr
			}
			if modelSelectionsNeedDownload(msel) && !rb.ModelTrust.Valid() {
				return nil, usagef("refusing to download models from an unsigned catalog")
			}
			plan.Models = mplan
			res.ModelsPath = modelsPath
		}
		res.DryRun = true
		res.Plan = plan
		res.Message = "dry-run: would install " + engine + " " + version
		res.Reload = &ReloadOutcome{Skipped: true, Reason: "--dry-run: no changes applied"}
		return res, nil
	}
	if rb.CatalogOnly {
		return nil, validationf("catalog-only resolution is only valid with --dry-run")
	}

	err = func() error {
		// Re-check root state under lock.
		state, err := LoadRootState(ctx, m.Root)
		if err != nil {
			return err
		}
		rootEntry, hasRoot := state.RootEntries[engine]
		res.RootEntry = hasRoot
		if hasRoot && !rootEntry.Enabled {
			res.Warnings = append(res.Warnings, "root config entry for "+engine+" is disabled; plugin will not run until it is enabled")
		}
		if _, has, lerr := LoadLedger(m.Paths, engine); lerr != nil {
			return lerr
		} else if has {
			return conflictf("plugin %s is already installed; use `voicego plugin update %s`", engine, engine)
		}
		link := symlinkPath(m, engine)
		if fi, lerr := os.Lstat(link); lerr == nil {
			kind := "activation path"
			if fi.Mode()&os.ModeSymlink != 0 {
				kind = "symlink"
			}
			return conflictf("unmanaged %s %s already exists; refusing to overwrite", kind, link)
		} else if !errors.Is(lerr, os.ErrNotExist) {
			return wrapErr(configedit.ExitOperational, "install", lerr, "stat %s", link)
		}
		engineDir := filepath.Join(m.pluginsRoot(), engine)
		if entries, derr := os.ReadDir(engineDir); derr == nil && len(entries) > 0 {
			return conflictf("unmanaged plugin directory %s already exists; refusing to overwrite", engineDir)
		} else if derr != nil && !errors.Is(derr, os.ErrNotExist) {
			return wrapErr(configedit.ExitOperational, "install", derr, "inspect %s", engineDir)
		}
		if _, derr := os.Lstat(res.VersionDir); derr == nil {
			return conflictf("version directory %s already exists", res.VersionDir)
		} else if !errors.Is(derr, os.ErrNotExist) {
			return wrapErr(configedit.ExitOperational, "install", derr, "stat %s", res.VersionDir)
		}

		// Stage and verify extracted contents.
		stagingDir, err := stageBundle(m, vb)
		if err != nil {
			return err
		}
		defer func() {
			if _, e := os.Lstat(stagingDir); e == nil {
				_ = removeTreeSafely(stagingDir)
			}
		}()
		template, tplWarnings, err := readStagedTemplate(stagingDir, vb)
		if err != nil {
			return err
		}
		res.Warnings = append(res.Warnings, tplWarnings...)

		// Determine effective config path and seed policy.
		var configPath string
		if hasRoot {
			configPath = strings.TrimSpace(rootEntry.Config)
			res.Warnings = append(res.Warnings, "root config entry governs "+engine+"; no drop-in will be created")
		} else {
			configPath = m.Paths.EngineConfigPath(engine)
		}
		var existingData []byte
		cfgExists := false
		if configPath != "" {
			existingData, cfgExists, err = readFileIfExists(configPath)
			if err != nil {
				if IsCode(err, configedit.ExitConflict) {
					return err
				}
				return wrapErr(configedit.ExitOperational, "install", err, "read engine config %s", configPath)
			}
		}
		if cfgExists {
			// Validate existing operator config against the new schema.
			if _, verr := ValidateConfigBytes(engine, existingData, vb.Manifest.ConfigSchemaForHost()); verr != nil {
				return verr
			}
		}
		seedConfig := !hasRoot && !cfgExists && template != nil && configPath != ""
		cv := rb.CatalogVer
		manifest := vb.Manifest
		modelsCatalog := cv != nil && len(cv.ModelAssets) > 0
		modelContext := modelsCatalog || shouldInjectModelsPath(manifest, cv, template)
		modelsPath := ""
		if modelContext {
			pathData := existingData
			pathExists := cfgExists
			if !pathExists && template != nil {
				pathData = template
				pathExists = true
			}
			mp, _, merr := resolveEffectiveModelsPath(pathData, pathExists, manifest, cv, m.Getenv)
			if merr != nil {
				return merr
			}
			modelsPath = mp
		}
		seedData := template
		if seedConfig && modelContext {
			injected, _, ierr := seedModelsPathConfig(template, manifest, cv, modelsPath)
			if ierr != nil {
				return ierr
			}
			seedData = injected
		}
		var modelLedger *ModelLedger
		var modelPlan *InstallModelPlan
		var modelSelections []modelSelection
		if modelsCatalog {
			modelLedger, err = LoadModelLedger(m.Paths, engine)
			if err != nil {
				return err
			}
			modelPlan, modelSelections, err = buildModelPlan(cv, rb.CatalogKey, version, modelsPath, modelLedger, req, engine, rb.pluginVersion(), m.Variant)
			if err != nil {
				return err
			}
			res.ModelsPath = modelsPath
			if seedConfig && modelContext && modelPlan != nil {
				// Seeded configs are fresh files derived from the shipped
				// template: reconcile stale template default_voice/default_language
				// with the model selection that will actually be installed. Existing
				// operator configs are never rewritten.
				seedData, err = reconcileSeededModelDefaults(seedData, modelPlan)
				if err != nil {
					return err
				}
			}
			if modelSelectionsNeedDownload(modelSelections) && !rb.ModelTrust.Valid() {
				return usagef("refusing to download models from an unsigned catalog")
			}
		}
		explicit := req.AllModels || len(req.Models) > 0
		needsModels := modelSelectionsNeedDownload(modelSelections)
		if needsModels && !req.Interactive && !req.Yes && !explicit {
			return usagef("model selection requires --yes or --model/--all-models when stdin is not a TTY")
		}
		if req.Interactive && req.ConfirmModels != nil && modelPlan != nil && !req.NoModels && needsModels {
			if cerr := req.ConfirmModels(modelPlan); cerr != nil {
				return cerr
			}
		}
		// Model-context installs run preflight and conformance against the
		// effective config (existing operator config or reconciled seed) so a
		// custom models_path and the selected models are exercised exactly as
		// they will be at runtime. Non-model installs keep the shipped template.
		conformanceConfig := template
		preflightConfig := conformanceConfig
		if modelContext {
			if cfgExists {
				conformanceConfig = existingData
				preflightConfig = existingData
			} else if seedConfig {
				conformanceConfig = seedData
				preflightConfig = seedData
			}
		}
		configAtInstall := template
		if cfgExists {
			configAtInstall = existingData
		} else if seedConfig {
			configAtInstall = seedData
		} else {
			configAtInstall = nil
		}
		var preparedModels []preparedModel
		var modelStagingDirs, modelRootDirs []string
		if len(modelSelections) > 0 {
			preparedModels, modelStagingDirs, modelRootDirs, err = m.stagePreparedModels(ctx, modelSelections, rb.ModelTrust, modelsPath, engine, rb.CatalogKey, rb.pluginVersion(), nowStamp)
			if err != nil {
				return err
			}
		}
		if len(modelStagingDirs) > 0 || len(modelRootDirs) > 0 {
			defer func() {
				cleanupModelStaging(modelStagingDirs)
				cleanupEmptyDirsReverse(modelRootDirs)
			}()
		}
		var newModelLedger *ModelLedger
		modelLedgerChanged := false
		if len(preparedModels) > 0 {
			newModelLedger = cloneModelLedger(modelLedger, engine)
			for _, pm := range preparedModels {
				upsertModelLedgerEntry(newModelLedger, pm.entry)
			}
			modelLedgerChanged = !modelLedgerEqual(modelLedger, newModelLedger)
		}
		stagedModelPaths := make([]string, 0, len(preparedModels))
		for _, pm := range preparedModels {
			stagedModelPaths = append(stagedModelPaths, pm.targetDir)
		}
		reqReport, rerr := PreflightRequirementsWithOptions(vb.Manifest, stagingDir, preflightConfig, m.Getenv, PreflightOptions{StagedModelPaths: stagedModelPaths})
		if reqReport != nil && (len(reqReport.Requirements) > 0 || len(reqReport.Missing) > 0) {
			res.Requirements = reqReport
			res.Warnings = append(res.Warnings, requirementWarnings(reqReport)...)
		}
		if rerr != nil {
			return rerr
		}
		binaryPath := vb.BundleBinaryPath(stagingDir)
		if err := m.checkConformance(ctx, binaryPath, engine, conformanceConfig, m.NoCheck || req.DisableCheck); err != nil {
			return err
		}

		// Plan config changes (user drop-in and optional config seed).
		var dropInPath string
		var dropInContent []byte
		var edits []configedit.Edit
		if !hasRoot {
			dropInPath = PluginDropInPath(m.Paths, engine)
			if exists, data, owned, oerr := dropInOwnershipMatches(dropInPath, nil); oerr != nil {
				return oerr
			} else if exists {
				_ = data
				_ = owned
				return conflictf("drop-in %s already exists and is not managed by a plugin ledger", dropInPath)
			}
			cfgRef := ""
			if configPath != "" && (cfgExists || seedConfig) {
				cfgRef = configPath
			}
			loadMode := "eager"
			if vb.Manifest.EngineDefaults != nil && vb.Manifest.EngineDefaults.Load != "" {
				loadMode = vb.Manifest.EngineDefaults.Load
			}
			dropInContent = DropInContent(engine, loadMode, cfgRef)
			edits = append(edits, EditReplaceFile(dropInPath, dropInContent))
		}
		if seedConfig {
			edits = append([]configedit.Edit{EditSeedFile(configPath, seedData)}, edits...)
		}
		var cs *configedit.ChangeSet
		if len(edits) > 0 {
			cs, err = svc.PlanWithOptions(ctx, edits, configedit.PlanOptions{})
			if err != nil {
				return err
			}
			// Validate the candidate config with staged plugin metadata before
			// touching the active layout.
			svc.IDs = stagedResolver{base: newDefaultResolver(m.Paths), engine: engine, md: StagedMetadata(vb.Manifest, seedData)}
			diags := svc.Validate(ctx, cs, configedit.ValidateOptions{})
			if bad, msgs := diagnosticsHaveErrors(diags); bad {
				return validationf("candidate config validation failed: %s", strings.Join(msgs, "; "))
			}
			svc.IDs = newDefaultResolver(m.Paths)
		}

		// Build ledger and journal.
		versionRec, err := versionRecordFromStaged(vb, stagingDir, rb.Asset, repoOf(rb.Plugin), rb.Source, nowStamp)
		if err != nil {
			return err
		}
		newLedger := &Ledger{
			SchemaVersion: LedgerSchemaVersion, Engine: engine,
			Active: version, Versions: map[string]*VersionRecord{version: versionRec},
			Status: LedgerStatusActive,
		}
		if dropInPath != "" {
			newLedger.DropInPath = dropInPath
			newLedger.DropInSHA256 = hashBytes(dropInContent)
		}
		if configPath != "" && (cfgExists || seedConfig) {
			newLedger.ConfigPath = configPath
		}
		if seedConfig {
			newLedger.ConfigSeeded = true
		}
		if configAtInstall != nil {
			newLedger.ConfigSHA256AtInstall = hashBytes(configAtInstall)
		}
		j := &PluginJournal{
			SchemaVersion: PluginJournalSchemaVersion, ID: newTxnID(m.Now), Op: OpInstall,
			State: JournalStateStaged, CreatedAt: nowStamp, UpdatedAt: nowStamp,
			Engine: engine, TargetVersion: version,
			StagingDir: stagingDir, VersionDir: res.VersionDir,
			SymlinkPath: link, NewSymlinkTarget: symlinkTargetFor(engine, version),
			NewLedger: newLedger, VersionDirCreated: true,
			DropInPath: dropInPath, DropInExisted: false, DropInBefore: nil,
			DropInAfter: dropInContent, DropInAfterExisted: dropInPath != "",
			ConfigPath: "", ConfigAfterExisted: false,
		}
		if seedConfig {
			j.ConfigPath = configPath
			j.ConfigExisted = false
			j.ConfigBefore = nil
			j.ConfigAfter = seedData
			j.ConfigAfterExisted = true
		}
		if len(preparedModels) > 0 || modelLedgerChanged {
			j.ModelTxn = true
			j.OldModelLedger = modelLedger
			j.NewModelLedger = newModelLedger
			j.ModelStagingDirs = append([]string(nil), modelStagingDirs...)
			j.ModelRootDirs = append([]string(nil), modelRootDirs...)
			for _, pm := range preparedModels {
				j.ModelTargetDirs = append(j.ModelTargetDirs, pm.targetDir)
			}
		}
		if err := writePluginJournal(m.Paths, j); err != nil {
			return err
		}
		journalActive := true
		compensate := func(cause error) error {
			if !journalActive {
				return cause
			}
			// Restore metadata resolver to the on-disk state before rollback.
			svc.IDs = newDefaultResolver(m.Paths)
			if _, rerr := rollbackJournal(ctx, svc, m.Paths, j); rerr != nil {
				return operationalf("install failed (%v); rollback failed (%v); journal kept at %s for recovery", cause, rerr, m.Paths.PluginJournal())
			}
			journalActive = false
			return cause
		}

		if err := failpoint.Hit("pluginmgr.STAGED"); err != nil {
			return compensate(err)
		}
		// Commit layout: rename staging into the version directory.
		if err := os.MkdirAll(engineDir, 0o755); err != nil {
			return compensate(wrapErr(configedit.ExitOperational, "install", err, "create engine directory %s", engineDir))
		}
		if err := os.Chmod(engineDir, 0o755); err != nil {
			return compensate(wrapErr(configedit.ExitOperational, "install", err, "chmod engine directory %s", engineDir))
		}
		if err := os.Rename(stagingDir, res.VersionDir); err != nil {
			return compensate(wrapErr(configedit.ExitOperational, "install", err, "commit version directory %s", res.VersionDir))
		}
		if err := syncDir(engineDir); err != nil {
			return compensate(err)
		}
		j.State = JournalStateActivating
		j.UpdatedAt = NowStamp(m.Now)
		if err := writePluginJournal(m.Paths, j); err != nil {
			return compensate(err)
		}
		if len(preparedModels) > 0 {
			for _, pm := range preparedModels {
				if _, e := os.Lstat(pm.targetDir); e == nil {
					return compensate(conflictf("model destination %s already exists; refusing to overwrite", pm.targetDir))
				} else if !errors.Is(e, os.ErrNotExist) {
					return compensate(wrapErr(configedit.ExitOperational, "install", e, "stat model destination %s", pm.targetDir))
				}
				if err := os.Rename(pm.stagingDir, pm.targetDir); err != nil {
					return compensate(wrapErr(configedit.ExitOperational, "install", err, "commit model directory %s", pm.targetDir))
				}
			}
			if err := syncDir(modelsPath); err != nil {
				return compensate(err)
			}
			if newModelLedger != nil {
				if err := SaveModelLedger(m.Paths, newModelLedger); err != nil {
					return compensate(err)
				}
			}
			if err := failpoint.Hit("pluginmgr.after-models"); err != nil {
				return compensate(err)
			}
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
		if cs != nil && len(cs.Files) > 0 {
			cs.Command = "plugin install"
			svc.IDs = newDefaultResolver(m.Paths)
			backupID, aerr := svc.ApplyLocked(ctx, cs, configedit.ApplyOptions{
				ActorUID: svc.ActorUID, Command: "plugin install", SkipPluginReconcile: true,
			})
			if aerr != nil {
				return compensate(aerr)
			}
			j.ConfigBackupID = string(backupID)
			if dropInPath != "" {
				if _, e := os.Lstat(dropInPath); e == nil {
					if cerr := os.Chmod(dropInPath, 0o644); cerr != nil {
						return compensate(wrapErr(configedit.ExitOperational, "install", cerr, "chmod drop-in %s", dropInPath))
					}
				}
			}
			// Record post-apply hashes.
			hashes := map[string]string{}
			for _, fc := range cs.Files {
				if data, exists, rerr := readFileIfExists(fc.ResolvedPath); rerr == nil && exists {
					hashes[fc.LogicalPath] = hashBytes(data)
				}
			}
			j.ConfigEntriesHashes = hashes
		}
		if err := failpoint.Hit("pluginmgr.after-config"); err != nil {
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

		res.Changed = true
		res.DropInPath = dropInPath
		res.ConfigPath = newLedger.ConfigPath
		res.ConfigSeeded = seedConfig
		res.Message = "installed " + engine + " " + version
		if modelsCatalog {
			for _, sel := range modelSelections {
				im := modelResultFromSelection(sel)
				im.CatalogKeyID = rb.CatalogKey
				im.PluginVersion = rb.pluginVersion()
				res.Models = append(res.Models, im)
			}
		}
		if vb.Unsigned {
			res.Warnings = append(res.Warnings, "installed unsigned bundle (--allow-unsigned)")
		}
		// Reload reasons.
		reasons := ReloadReasons{DropInPaths: nil, SymlinkChanged: true, RootEntry: hasRoot}
		if dropInPath != "" {
			reasons.DropInPaths = []string{dropInPath}
		}
		if seedConfig {
			reasons.ConfigPaths = []string{configPath}
		}
		res.Reload = m.reloadIfNeeded(ctx, req.NoReload, reasons)
		return nil
	}()
	if err != nil {
		return nil, err
	}
	return res, nil
}

func repoOf(p *CatalogPlugin) string {
	if p == nil {
		return ""
	}
	return p.SourceRepo
}

func pick(cond bool, a, b string) string {
	if cond {
		return a
	}
	return b
}

func requirementWarnings(rep *RequirementReport) []string {
	if rep == nil {
		return nil
	}
	var out []string
	for _, r := range rep.Requirements {
		if r.Optional && !r.Satisfied {
			out = append(out, "optional runtime requirement "+r.ID+" is not satisfied")
		}
	}
	return out
}
