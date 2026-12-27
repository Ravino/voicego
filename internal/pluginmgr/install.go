package pluginmgr

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"voicego/internal/configedit"
	"voicego/internal/hostcompat"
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
	Assets        []string
	AllAssets     bool
	NoAssets      bool
	AssetKind     string
	AssetOptions  map[string]string
	Yes           bool
	Interactive   bool
	Offline       bool
	Force         bool
	// Asset selectors accepted by plugin install. Explicit flags override the
	// default recommended set; Recommended restricts to recommended assets.
	Language    string
	Voice       string
	Recommended bool
}

// DryRunPlan describes changes a dry-run would make.
type DryRunPlan struct {
	Engine              string                     `json:"engine"`
	Version             string                     `json:"version,omitempty"`
	VersionDir          string                     `json:"version_dir,omitempty"`
	SymlinkTarget       string                     `json:"symlink_target,omitempty"`
	DropInPath          string                     `json:"dropin_path,omitempty"`
	DropInContent       string                     `json:"dropin_content,omitempty"`
	ConfigPath          string                     `json:"config_path,omitempty"`
	ConfigSeed          bool                       `json:"config_seed,omitempty"`
	RootEntry           bool                       `json:"root_entry,omitempty"`
	RemoveDropIn        bool                       `json:"remove_dropin,omitempty"`
	RemoveConfig        bool                       `json:"remove_config,omitempty"`
	TrashDir            string                     `json:"trash_dir,omitempty"`
	MoveVersions        []string                   `json:"move_versions,omitempty"`
	Assets              []AssetActionView          `json:"assets,omitempty"`
	AssetSeeds          []AssetSeedView            `json:"seeds,omitempty"`
	AssetSkipped        []AssetSeedView            `json:"seeds_skipped,omitempty"`
	Host                *hostcompat.HostProfile    `json:"host,omitempty"`
	ConformanceDeferred bool                       `json:"conformance_deferred,omitempty"`
	ConformanceMessage  string                     `json:"conformance_message,omitempty"`
	Requirements        *RequirementReport         `json:"requirements,omitempty"`
	CatalogProviders    []PreflightCatalogProvider `json:"catalog_providers,omitempty"`
}

// OperationResult is the JSON result of install/update/remove/rollback.
type OperationResult struct {
	Action           string                     `json:"action"`
	Engine           string                     `json:"engine"`
	DisplayName      string                     `json:"display_name,omitempty"`
	Version          string                     `json:"version,omitempty"`
	PreviousVersion  string                     `json:"previous_version,omitempty"`
	Changed          bool                       `json:"changed"`
	DryRun           bool                       `json:"dry_run,omitempty"`
	Available        bool                       `json:"available,omitempty"`
	VersionDir       string                     `json:"version_dir,omitempty"`
	Symlink          string                     `json:"symlink,omitempty"`
	DropInPath       string                     `json:"dropin_path,omitempty"`
	ConfigPath       string                     `json:"config_path,omitempty"`
	ConfigSeeded     bool                       `json:"config_seeded,omitempty"`
	RootEntry        bool                       `json:"root_entry,omitempty"`
	Message          string                     `json:"message,omitempty"`
	Warnings         []string                   `json:"warnings,omitempty"`
	Requirements     *RequirementReport         `json:"requirements,omitempty"`
	Reload           *ReloadOutcome             `json:"reload,omitempty"`
	Recovery         []RecoveryEvent            `json:"recovery,omitempty"`
	Plan             *DryRunPlan                `json:"plan,omitempty"`
	Sources          *ResolvedSource            `json:"source,omitempty"`
	Assets           []AssetActionView          `json:"assets,omitempty"`
	AssetSeeds       []AssetSeedView            `json:"seeds,omitempty"`
	AssetSkipped     []AssetSeedView            `json:"seeds_skipped,omitempty"`
	Host             *hostcompat.HostProfile    `json:"host,omitempty"`
	CatalogProviders []PreflightCatalogProvider `json:"catalog_providers,omitempty"`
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
	CatalogOnly bool
	// Template is the validated config template read from the bundle during
	// dry-run preview; real installs read it from the staging tree.
	Template []byte
	// PreviewDeferral explains why bundle metadata was unavailable for a
	// catalog-only dry-run preview, or is empty when the bundle was read.
	PreviewDeferral string
	// PreviewStage is a temporary extraction of Bundle used only during dry-run
	// preview so requirement preflight sees the same staged files as a real
	// install. The caller owns and cleans it up.
	PreviewStage *previewBundleStage
	// pinnedCatalogMgr is a shallow Manager view whose CatalogURL points at
	// the verified cache entry for CatalogRes, so asset phases in the same
	// Install reuse the already fetched catalog.
	pinnedCatalogMgr *Manager
}

// previewBundleStage is a temporary extraction of a verified bundle for
// dry-run planning. Cleanup removes the directory.
type previewBundleStage struct {
	Dir string
}

func (s *previewBundleStage) Cleanup() {
	if s == nil || s.Dir == "" {
		return
	}
	_ = os.RemoveAll(s.Dir)
	s.Dir = ""
}

// CleanupPreview releases the temporary dry-run bundle extraction, if any.
func (rb *resolvedBundle) CleanupPreview() {
	if rb == nil {
		return
	}
	rb.PreviewStage.Cleanup()
	rb.PreviewStage = nil
}

// previewPluginDir returns the staged bundle directory used to preflight
// bundled runtime requirements during dry-run planning.
func (rb *resolvedBundle) previewPluginDir() string {
	if rb == nil || rb.PreviewStage == nil {
		return ""
	}
	return rb.PreviewStage.Dir
}

// manifestNeedsStagedDir reports whether any runtime requirement can only be
// satisfied by a file inside the extracted bundle tree.
func manifestNeedsStagedDir(mf *Manifest) bool {
	if mf == nil || mf.Runtime == nil {
		return false
	}
	for _, req := range mf.Runtime.Requirements {
		if strings.TrimSpace(req.BundledPath) == "" {
			continue
		}
		for _, p := range req.ProvidedBy {
			if p == "bundled" {
				return true
			}
		}
	}
	return false
}

// extractPreviewBundle unpacks a verified bundle into a private temporary
// directory for dry-run preflight. The caller must call Cleanup.
func (m *Manager) extractPreviewBundle(vb *VerifiedBundle) (*previewBundleStage, error) {
	if vb == nil {
		return nil, validationf("preview requires a verified bundle")
	}
	dir, err := m.newStagingDir("voicego-preview-stage-")
	if err != nil {
		return nil, wrapErr(configedit.ExitOperational, "preview", err, "create preview stage directory")
	}
	if err := vb.ExtractTo(dir); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	return &previewBundleStage{Dir: dir}, nil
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
	if idx.verified && strings.TrimSpace(idx.SignedKeyID) != "" {
		res.CatalogKey = idx.SignedKeyID
	}
	host, herr := m.hostProfile()
	if herr != nil {
		return nil, herr
	}
	asset, _, awarn, err := SelectAssetForHost(cv, host, m.Variant)
	if err != nil {
		var se *hostcompat.SelectionError
		if errors.As(err, &se) {
			return nil, wrapErr(configedit.ExitValidation, "asset", se, "select asset for %s", se.AssetID)
		}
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
		if !req.NoAssets {
			vb, template, warnings, deferral, stage, werr := m.previewCatalogBundle(ctx, host, p, key, target, cv, asset, req.Offline, allowUnsigned)
			if werr != nil {
				return nil, werr
			}
			res.Warnings = append(res.Warnings, warnings...)
			if vb != nil {
				res.Bundle = vb
				res.Template = template
				res.PreviewStage = stage
				res.Resolved.SHA256Sig = vb.SignatureKeyID
				if vb.Manifest.DisplayName != "" {
					res.DisplayName = vb.Manifest.DisplayName
				}
				res.Warnings = append(res.Warnings, vb.Warnings...)
			} else {
				stage.Cleanup()
				res.PreviewDeferral = deferral
			}
		}
		return res, nil
	}
	opts := m.downloadOptions()
	opts.Label = pluginDownloadLabel(p.Engine, key, target)
	path, hit, err := DownloadAsset(ctx, *asset, opts)
	if err != nil {
		return nil, err
	}
	if hit {
		res.Warnings = append(res.Warnings, "using cached download for "+DescribeAssetShort(asset.SHA256))
	}
	if err := verifyStagedVersionAsset(host, asset, path); err != nil {
		return nil, err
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
	if err := verifyCatalogBundle(vb, p, key, target, cv); err != nil {
		return nil, err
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

func verifyCatalogBundle(vb *VerifiedBundle, p *CatalogPlugin, key, target string, cv *CatalogVersion) error {
	wantEngine := p.Engine
	if wantEngine == "" {
		wantEngine = key
	}
	if vb.Manifest.Engine != wantEngine {
		return validationf("catalog plugin %s provides engine %q but bundle declares engine %q", key, wantEngine, vb.Manifest.Engine)
	}
	if !SameSemVer(target, vb.Manifest.PluginVersion) {
		return validationf("catalog version %s does not match bundle manifest version %s", target, vb.Manifest.PluginVersion)
	}
	if strings.TrimSpace(cv.PluginVersion) != "" && !SameSemVer(cv.PluginVersion, vb.Manifest.PluginVersion) {
		return validationf("catalog version %s plugin_version %s does not match bundle manifest version %s", target, cv.PluginVersion, vb.Manifest.PluginVersion)
	}
	return nil
}

// previewCatalogBundle obtains catalog bundle metadata for a dry-run preview
// without writing the download cache, plugin state or runtime config. A valid
// cached download is reused; local or remote bundles are fetched into a
// private temporary directory and removed before returning. A staged bundle
// extraction needed for template validation is returned to the caller for
// cleanup after preview. When metadata is
// genuinely unavailable (for example an offline cache miss or fetch failure)
// it returns a warning rather than failing the preview; the caller then
// reports option/seed validation as deferred. Validation failures from a
// bundle that was obtained are propagated so preview matches real install.
func (m *Manager) previewCatalogBundle(ctx context.Context, host hostcompat.HostProfile, p *CatalogPlugin, key, target string, cv *CatalogVersion, asset *CatalogAsset, offline, allowUnsigned bool) (outVB *VerifiedBundle, outTemplate []byte, outWarnings []string, outDeferral string, outStage *previewBundleStage, outErr error) {
	var stage *previewBundleStage
	defer func() {
		if outErr != nil && stage != nil {
			stage.Cleanup()
		}
	}()
	var ring *KeyRing
	var err error
	if strings.TrimSpace(p.PublisherKey) != "" {
		ring, err = PublisherKeyRing(p.PublisherKey)
	} else {
		ring, err = m.localTrustRing()
	}
	if err != nil {
		return nil, nil, nil, "", nil, err
	}
	if asset == nil {
		return nil, nil, nil, "", nil, validationf("selected version asset is missing")
	}
	hash := strings.ToLower(strings.TrimSpace(asset.SHA256))
	cachePath := filepath.Join(m.Paths.DownloadsDir(), hash)
	path := ""
	cached, verr := verifyCachedDownload(cachePath, asset.SHA256, asset.Size)
	if verr != nil {
		return nil, nil, nil, "bundle metadata unavailable from the download cache (" + verr.Error() + ")", nil, nil
	}
	if cached {
		path = cachePath
	} else {
		if offline || m.Offline {
			return nil, nil, nil, "asset is not in the offline download cache", nil, nil
		}
		tmpDir, terr := m.newStagingDir("voicego-preview-bundle-")
		if terr != nil {
			return nil, nil, nil, "preview temp directory: " + terr.Error(), nil, nil
		}
		defer func() { _ = os.RemoveAll(tmpDir) }()
		downloaded, _, derr := DownloadAsset(ctx, *asset, DownloadOptions{
			HTTPClient: m.HTTPClient, Dir: tmpDir, Offline: false, Getenv: m.Getenv,
			Progress: m.Progress, Label: pluginDownloadLabel(p.Engine, key, target),
		})
		if derr != nil {
			if configedit.IsCode(derr, configedit.ExitValidation) {
				return nil, nil, nil, "", nil, derr
			}
			return nil, nil, nil, derr.Error(), nil, nil
		}
		if verr := verifyStagedVersionAsset(host, asset, downloaded); verr != nil {
			if configedit.IsCode(verr, configedit.ExitValidation) {
				return nil, nil, nil, "", nil, verr
			}
			return nil, nil, nil, verr.Error(), nil, nil
		}
		path = downloaded
	}
	vb, err := InspectBundle(path, ring, m.AllowUnsigned || allowUnsigned, m.Version)
	if err != nil {
		return nil, nil, nil, "", nil, err
	}
	if err := verifyCatalogBundle(vb, p, key, target, cv); err != nil {
		return nil, nil, nil, "", nil, err
	}
	var template []byte
	var warnings []string
	// Extract before the deferred tmpDir removal above: even a template-less
	// bundle needs a stable staged tree for requirement preflight, and a
	// downloaded uncached bundle lives only inside tmpDir.
	if vb.TemplateRelPath() != "" || manifestNeedsStagedDir(vb.Manifest) {
		var serr error
		stage, serr = m.extractPreviewBundle(vb)
		if serr != nil {
			return nil, nil, nil, "", nil, serr
		}
		if vb.TemplateRelPath() != "" {
			tpl, twarn, rerr := readStagedTemplate(stage.Dir, vb)
			if rerr != nil {
				return nil, nil, nil, "", nil, rerr
			}
			template = tpl
			warnings = append(warnings, twarn...)
		}
	}
	return vb, template, warnings, "", stage, nil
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
	if req.NoAssets && (len(req.Assets) > 0 || req.AllAssets || req.AssetKind != "" || len(req.AssetOptions) > 0 ||
		strings.TrimSpace(req.Language) != "" || strings.TrimSpace(req.Voice) != "" || req.Recommended) {
		return nil, usagef("--no-assets cannot be combined with asset selection options")
	}
	if len(req.Assets) > 0 && (req.AllAssets || req.AssetKind != "" ||
		strings.TrimSpace(req.Language) != "" || strings.TrimSpace(req.Voice) != "" || req.Recommended) {
		return nil, usagef("--asset cannot be combined with --all-assets, --asset-kind, asset selectors or --recommended")
	}
	if req.AllAssets && req.AssetKind != "" {
		return nil, usagef("--all-assets cannot be combined with --asset-kind")
	}
	if req.AllAssets && req.Recommended {
		return nil, usagef("--all-assets cannot be combined with --recommended")
	}
	var res *OperationResult
	err := m.withLock(ctx, func(svc *configedit.Service, rec *ReconcileResult) error {
		rb, err := m.resolveInstallBundle(ctx, req)
		if err != nil {
			return err
		}
		defer rb.CleanupPreview()
		explicit := len(req.Assets) > 0 || req.AllAssets || req.AssetKind != "" || len(req.AssetOptions) > 0 ||
			strings.TrimSpace(req.Language) != "" || strings.TrimSpace(req.Voice) != "" || req.Recommended
		assetsPlanned := false
		if !req.NoAssets {
			if explicit {
				assetsPlanned = true
			} else {
				has, warns, rerr := m.autoRecommendedInstallAssets(ctx, rb.engineName(), rb, req)
				if rerr != nil {
					return rerr
				}
				assetsPlanned = has
				rb.Warnings = uniqueStrings(append(rb.Warnings, warns...))
			}
		}
		assetMgr := rb.catalogAssetManager(m)
		r, pluginJournal, err := assetMgr.installLocked(ctx, svc, req, rb, rec, assetsPlanned)
		if err != nil {
			return err
		}
		res = r
		if req.NoAssets {
			return nil
		}
		join := &freshAssetJoin{}
		if assetsPlanned && !req.DryRun {
			join.journal = pluginJournal
		}
		ireq := AssetInstallRequest{
			Engine: r.Engine, Assets: req.Assets, All: req.AllAssets,
			Kind: req.AssetKind, Language: req.Language, Voice: req.Voice,
			RecommendedOnly: req.Recommended || !explicit,
			InstallOptions:  req.AssetOptions, DryRun: req.DryRun,
			Yes: req.Yes, Offline: req.Offline, AllowUnsigned: req.AllowUnsigned,
			NoReload: req.NoReload, Force: req.Force,
			freshJoin: join,
		}
		if !explicit && !assetsPlanned {
			return nil
		}
		if req.DryRun {
			var manifest *Manifest
			if rb.Bundle != nil {
				manifest = rb.Bundle.Manifest
			}
			if rb.PreviewStage == nil && rb.Bundle != nil && manifestNeedsStagedDir(manifest) {
				stage, serr := m.extractPreviewBundle(rb.Bundle)
				if serr != nil {
					return serr
				}
				rb.PreviewStage = stage
			}
			ar, aerr := previewInstallAssets(ctx, rb.catalogAssetManager(m), r.Engine, manifest, rb.pluginVersion(), rb.Template, rb.PreviewDeferral, rb.previewPluginDir(), ireq)
			if aerr != nil {
				return aerr
			}
			attachAssetResult(r, ar)
			fillPlanAssetResult(r.Plan, ar)
			if len(ar.Assets) > 0 && hasMutatingInstallPlan(ar.Assets) {
				msg := "staged conformance requires selected catalog data"
				if r.Plan != nil {
					r.Plan.ConformanceDeferred = true
					r.Plan.ConformanceMessage = msg
				}
			}
			return nil
		}
		ar, aerr := installAssetsLocked(ctx, rb.catalogAssetManager(m), svc, ireq)
		if aerr != nil {
			if join.rolledBack {
				return aerr
			}
			if join.taken {
				// The joined transaction failed and its compensation either left
				// the combined journal for recovery or already rolled it back.
				return aerr
			}
			if join.journal != nil {
				return m.rollbackHeldFreshInstall(ctx, svc, join.journal, req.NoReload, aerr)
			}
			return m.rollbackPluginAfterAssetFailure(ctx, svc, pluginJournal, req.NoReload, aerr)
		}
		if join.journal != nil && !join.committed {
			// No asset mutations were needed; finish the held plugin journal.
			if ferr := m.finalizeHeldFreshInstall(svc, join.journal); ferr != nil {
				return ferr
			}
		}
		attachAssetResult(r, ar)
		if assetsPlanned {
			if r.Reload == nil || !r.Reload.Attempted {
				reasons := pluginInstallReloadReasons(r)
				if len(join.assetConfigPaths) > 0 {
					reasons.ConfigPaths = uniqueStrings(append(reasons.ConfigPaths, join.assetConfigPaths...))
				}
				r.Reload = m.reloadIfNeeded(ctx, req.NoReload, reasons)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func pluginInstallReloadReasons(res *OperationResult) ReloadReasons {
	reasons := ReloadReasons{SymlinkChanged: true}
	if res == nil {
		return reasons
	}
	reasons.RootEntry = res.RootEntry
	if res.DropInPath != "" {
		reasons.DropInPaths = []string{res.DropInPath}
	}
	if res.ConfigSeeded && res.ConfigPath != "" {
		reasons.ConfigPaths = []string{res.ConfigPath}
	}
	return reasons
}

// finalizeHeldFreshInstall commits a held fresh-install journal when the asset
// phase produced no mutations.
func (m *Manager) finalizeHeldFreshInstall(svc *configedit.Service, j *PluginJournal) error {
	if j == nil {
		return nil
	}
	j.AssetPending = false
	j.AssetTxn = false
	j.AssetOp = ""
	j.State = JournalStateFinalizing
	j.UpdatedAt = NowStamp(m.Now)
	if err := writePluginJournal(m.Paths, j); err != nil {
		return err
	}
	return removePluginJournal(m.Paths)
}

// rollbackHeldFreshInstall rolls back a held plugin journal when the asset
// phase failed before taking ownership of the combined transaction.
func (m *Manager) rollbackHeldFreshInstall(ctx context.Context, svc *configedit.Service, j *PluginJournal, noReload bool, cause error) error {
	svc.IDs = newDefaultResolver(m.Paths)
	if _, rerr := rollbackJournal(ctx, svc, m.Paths, j); rerr != nil {
		return operationalf("asset operation failed (%v); plugin rollback failed (%v)", cause, rerr)
	}
	reasons := pluginInstallReloadReasons(&OperationResult{
		DropInPath: j.DropInPath, ConfigPath: j.ConfigPath, ConfigSeeded: j.ConfigPath != "",
	})
	_ = m.reloadIfNeeded(ctx, noReload, reasons)
	return cause
}

// catalogAssetManager returns the manager used for the asset phases of this
// install. When a remote catalog was loaded and its verified cache entry holds
// the same bytes, a shallow Manager view pins CatalogURL to that cache entry so
// later catalog loads in the same Install do not fetch it again.
func (rb *resolvedBundle) catalogAssetManager(m *Manager) *Manager {
	if rb == nil || m == nil {
		return m
	}
	if rb.pinnedCatalogMgr != nil {
		return rb.pinnedCatalogMgr
	}
	if rb.CatalogRes == nil {
		return m
	}
	pinned := m.pinnedCatalogManager(rb.CatalogRes)
	if pinned == nil {
		return m
	}
	rb.pinnedCatalogMgr = pinned
	return pinned
}

func (m *Manager) pinnedCatalogManager(idx *IndexResult) *Manager {
	if m == nil || idx == nil || len(idx.Bytes) == 0 {
		return nil
	}
	src := ResolveCatalogSource(m.CatalogURL, m.Getenv)
	if src.Local {
		return nil
	}
	opts := m.IndexOptions("", m.AllowUnsigned || idx.Unsigned)
	ring, err := opts.trustRing(src)
	if err != nil || ring == nil {
		return nil
	}
	cacheDir, err := opts.cacheDir()
	if err != nil {
		return nil
	}
	cachePath := filepath.Join(cacheDir, "plugin-index-v2.json")
	data, err := os.ReadFile(cachePath)
	if err != nil || !bytes.Equal(data, idx.Bytes) {
		return nil
	}
	clone := *m
	clone.CatalogURL = cachePath
	clone.TrustKeyPath = ""
	clone.TrustKeys = ring
	return &clone
}

func (m *Manager) autoRecommendedInstallAssets(ctx context.Context, engine string, rb *resolvedBundle, req InstallRequest) (bool, []string, error) {
	idx := rb.CatalogRes
	var warnings []string
	if idx == nil {
		loaded, err := m.loadCatalogWithOfflineAllow(ctx, req.Offline || m.Offline, req.AllowUnsigned)
		if err != nil || loaded == nil {
			msg := "catalog unavailable; installing plugin without catalog assets"
			if err != nil {
				msg = "catalog unavailable (" + err.Error() + "); installing plugin without catalog assets"
			}
			return false, []string{msg}, nil
		}
		idx = loaded
		// Keep the loaded catalog on the resolved bundle so the install and
		// asset phases do not fetch it again.
		rb.CatalogRes = idx
	}
	if idx.Catalog == nil {
		if req.File != "" {
			return false, []string{fmt.Sprintf("no catalog asset descriptors for %s; installing plugin without assets", engine)}, nil
		}
		return false, warnings, nil
	}
	key := rb.PluginKey
	if key == "" {
		key = rb.engineName()
	}
	if key == "" {
		key = engine
	}
	_, p, ok := findCatalogPluginLoose(idx.Catalog, key)
	if !ok {
		if req.File != "" {
			warnings = append(warnings, fmt.Sprintf("catalog has no asset descriptors for %s; installing plugin without assets", engine))
		}
		return false, warnings, nil
	}
	var manifest *Manifest
	if rb.Bundle != nil {
		manifest = rb.Bundle.Manifest
	}
	if manifest == nil && strings.TrimSpace(rb.pluginVersion()) != "" {
		// Catalog-only dry-runs resolve the bundle lazily; use its catalog
		// plugin version so applicable descriptors can be previewed.
		manifest = &Manifest{SchemaVersion: ManifestSchemaVersion, PluginVersion: rb.pluginVersion()}
	}
	descs := applicableAssetDescriptors(p.Assets, manifest, m.Version)
	if len(descs) == 0 {
		if req.File != "" {
			warnings = append(warnings, fmt.Sprintf("no catalog asset descriptors for %s; installing plugin without assets", engine))
		}
		return false, warnings, nil
	}
	host, herr := m.hostProfile()
	if herr != nil {
		return false, warnings, herr
	}
	env := &assetEnv{
		m: m, engine: engine, manifest: manifest, pluginVersion: rb.pluginVersion(),
		host: host, catalog: idx, pluginCatalog: p, descriptors: descs,
	}
	for _, a := range descs {
		if !a.Recommended {
			continue
		}
		ok, err := env.descriptorCompatible(a, req.AssetOptions)
		if err != nil {
			return false, warnings, err
		}
		if ok {
			return true, warnings, nil
		}
	}
	return false, warnings, nil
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

func (m *Manager) installLocked(ctx context.Context, svc *configedit.Service, req InstallRequest, rb *resolvedBundle, rec *ReconcileResult, assetsPlanned bool) (*OperationResult, *PluginJournal, error) {
	var installedJournal *PluginJournal
	vb := rb.Bundle
	engine := rb.engineName()
	if !validEngineName(engine) {
		return nil, nil, validationf("invalid engine name %q", engine)
	}
	if vb == nil && !rb.CatalogOnly {
		return nil, nil, validationf("install bundle for %s was not resolved", engine)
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
		return nil, nil, err
	}
	_, hasRoot := preState.RootEntries[engine]
	res.RootEntry = hasRoot

	if req.DryRun {
		_, _, cerr := m.checkDryRunConflicts(engine, hasRoot)
		if cerr != nil {
			return nil, nil, cerr
		}
		plan := &DryRunPlan{
			Engine: engine, Version: version, VersionDir: res.VersionDir,
			SymlinkTarget: symlinkTargetFor(engine, version), RootEntry: hasRoot,
		}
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
			_, cfgExists, rerr = readFileIfExists(cfgPath)
			if rerr != nil {
				return nil, nil, wrapErr(configedit.ExitOperational, "install", rerr, "read engine config")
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
		res.DryRun = true
		res.Plan = plan
		res.Message = "dry-run: would install " + engine + " " + version
		res.Reload = &ReloadOutcome{Skipped: true, Reason: "--dry-run: no changes applied"}
		return res, nil, nil
	}
	if rb.CatalogOnly {
		return nil, nil, validationf("catalog-only resolution is only valid with --dry-run")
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
		seedData := template
		conformanceConfig := template
		preflightConfig := template
		if cfgExists {
			conformanceConfig = existingData
			preflightConfig = existingData
		}
		configAtInstall := template
		if cfgExists {
			configAtInstall = existingData
		} else if seedConfig {
			configAtInstall = seedData
		} else {
			configAtInstall = nil
		}
		preflightOpts := PreflightOptions{}
		holdForAssets := !req.NoAssets && assetsPlanned
		if holdForAssets && rb.CatalogRes == nil {
			// Explicit --file installs reach the catalog first here. Load it once
			// and reuse the verified cache entry for staging and asset install.
			idx, lerr := m.loadCatalogWithOfflineAllow(ctx, req.Offline || m.Offline, req.AllowUnsigned)
			if lerr != nil {
				return lerr
			}
			rb.CatalogRes = idx
		}
		if holdForAssets {
			assetMgr := rb.catalogAssetManager(m)
			explicit := len(req.Assets) > 0 || req.AllAssets || req.AssetKind != "" || len(req.AssetOptions) > 0 ||
				strings.TrimSpace(req.Language) != "" || strings.TrimSpace(req.Voice) != "" || req.Recommended
			ireq := AssetInstallRequest{
				Engine: engine, Assets: req.Assets, All: req.AllAssets,
				Kind: req.AssetKind, Language: req.Language, Voice: req.Voice,
				RecommendedOnly: req.Recommended || !explicit,
				InstallOptions:  req.AssetOptions, DryRun: false,
				Yes: req.Yes, Offline: req.Offline, AllowUnsigned: req.AllowUnsigned,
				NoReload: req.NoReload, Force: req.Force,
			}
			stage, serr := prepareFreshInstallAssets(ctx, assetMgr, engine, vb.Manifest, rb.pluginVersion(), template, preflightConfig, ireq)
			if serr != nil {
				return serr
			}
			defer stage.Cleanup()
			if len(stage.Providers) > 0 {
				preflightOpts.CatalogProviders = stage.Providers
			}
			preflightConfig = stage.OverlayConfig
			conformanceConfig = stage.OverlayConfig
		}
		reqReport, rerr := PreflightRequirementsWithOptions(vb.Manifest, stagingDir, preflightConfig, m.Getenv, preflightOpts)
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
			AssetTxn: holdForAssets, AssetOp: "", AssetPending: holdForAssets,
		}
		if holdForAssets {
			j.AssetOp = OpAssetInstall
		}
		if seedConfig {
			j.ConfigPath = configPath
			j.ConfigExisted = false
			j.ConfigBefore = nil
			j.ConfigAfter = seedData
			j.ConfigAfterExisted = true
		}
		installedJournal = j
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
		res.Changed = true
		res.DropInPath = dropInPath
		res.ConfigPath = newLedger.ConfigPath
		res.ConfigSeeded = seedConfig
		res.Message = "installed " + engine + " " + version
		if vb.Unsigned {
			res.Warnings = append(res.Warnings, "installed unsigned bundle (--allow-unsigned)")
		}
		if holdForAssets {
			// Keep the plugin transaction open until the asset phase either
			// commits into the same journal or rolls the plugin back.
			return nil
		}
		if err := removePluginJournal(m.Paths); err != nil {
			return compensate(err)
		}
		journalActive = false
		_ = failpoint.Hit("pluginmgr.finalized")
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
		return nil, nil, err
	}
	return res, installedJournal, nil
}

// rollbackPluginAfterAssetFailure restores the plugin state when an asset
// transaction fails after the plugin install/update transaction finalized.
// If an asset journal is still pending, recovery owns the combined state and
// the plugin rollback is skipped.
func (m *Manager) rollbackPluginAfterAssetFailure(ctx context.Context, svc *configedit.Service, j *PluginJournal, noReload bool, cause error) error {
	if j == nil {
		return cause
	}
	if _, pending, err := loadPluginJournal(m.Paths); err != nil {
		return operationalf("asset operation failed (%v) and plugin journal check failed (%v)", cause, err)
	} else if pending {
		return operationalf("asset operation failed (%v); asset journal kept for recovery", cause)
	}
	svc.IDs = newDefaultResolver(m.Paths)
	if _, rerr := rollbackJournal(ctx, svc, m.Paths, j); rerr != nil {
		return operationalf("asset operation failed (%v); plugin rollback failed (%v)", cause, rerr)
	}
	reasons := ReloadReasons{SymlinkChanged: true}
	if j.DropInPath != "" {
		reasons.DropInPaths = []string{j.DropInPath}
	}
	if j.ConfigPath != "" {
		reasons.ConfigPaths = []string{j.ConfigPath}
	}
	_ = m.reloadIfNeeded(ctx, noReload, reasons)
	return cause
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

func hasMutatingInstallPlan(views []AssetActionView) bool {
	for _, v := range views {
		if v.Action == "install" || v.Action == "update" || v.Action == "reinstall" {
			return true
		}
	}
	return false
}
