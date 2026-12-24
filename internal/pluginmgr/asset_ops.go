package pluginmgr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"voicego/internal/configedit"
	"voicego/internal/hostcompat"
	enginehost "voicego/internal/plugin"
	"voicego/internal/testutil/failpoint"
)

// AssetListRequest lists catalog and installed assets. Engine may be empty to
// list every installed plugin and known catalog engine.
type AssetListRequest struct {
	Engine          string
	Kind            string
	InstalledOnly   bool
	Offline         bool
	CompatibleOnly  bool
	RecommendedOnly bool
	Language        string
	Voice           string
	Query           string
	AllowUnsigned   bool
}

// AssetInstallRequest installs one or more catalog assets.
type AssetInstallRequest struct {
	Engine          string
	Assets          []string
	All             bool
	AllOfKind       bool
	Kind            string
	RecommendedOnly bool
	Language        string
	Voice           string
	InstallOptions  map[string]string
	DryRun          bool
	Yes             bool
	Offline         bool
	AllowUnsigned   bool
	NoReload        bool
	Force           bool
	NoSeeds         bool
	freshJoin       *freshAssetJoin
}

// freshAssetJoin links a fresh plugin install journal to its asset phase so
// both commit or roll back under one recovery record.
type freshAssetJoin struct {
	journal          *PluginJournal
	taken            bool
	rolledBack       bool
	committed        bool
	assetConfigPaths []string
}

// AssetUpdateRequest updates installed assets to the current catalog version.
type AssetUpdateRequest struct {
	Engine        string
	Assets        []string
	All           bool
	Check         bool
	DryRun        bool
	Yes           bool
	Offline       bool
	AllowUnsigned bool
	NoReload      bool
	Force         bool
}

// AssetRemoveRequest removes managed asset trees and ledger entries.
type AssetRemoveRequest struct {
	Engine        string
	Assets        []string
	Cascade       bool
	Force         bool
	DryRun        bool
	Yes           bool
	Offline       bool
	AllowUnsigned bool
	NoReload      bool
}

// AssetVerifyRequest verifies installed asset trees.
type AssetVerifyRequest struct {
	Engine string
	Assets []string
}

// AssetVerifyView is one verified asset row.
type AssetVerifyView struct {
	ID         string   `json:"id"`
	Kind       string   `json:"kind,omitempty"`
	Path       string   `json:"path"`
	State      string   `json:"state"`
	OK         bool     `json:"ok"`
	Message    string   `json:"message,omitempty"`
	Warnings   []string `json:"warnings,omitempty"`
	TreeDigest string   `json:"tree_digest,omitempty"`
	Files      int      `json:"files,omitempty"`
	Bytes      int64    `json:"bytes,omitempty"`
}

// AssetVerifyResult is the JSON envelope for asset verify.
type AssetVerifyResult struct {
	SchemaVersion int                    `json:"schema_version"`
	Engine        string                 `json:"engine"`
	Host          hostcompat.HostProfile `json:"host"`
	OK            bool                   `json:"ok"`
	Warnings      []string               `json:"warnings,omitempty"`
	Assets        []AssetVerifyView      `json:"assets"`
}

// ListAssets returns catalog asset views and installed-only ledger entries.
// Engine may be empty to aggregate every installed plugin and every plugin
// known to the catalog.
func ListAssets(ctx context.Context, m *Manager, req AssetListRequest) (*AssetListResult, error) {
	if m == nil {
		return nil, operationalf("nil plugin manager")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	req.Engine = strings.TrimSpace(req.Engine)
	host, err := m.hostProfile()
	if err != nil {
		return nil, err
	}
	kinds := parseAssetKinds(req.Kind)
	res := &AssetListResult{SchemaVersion: 1, Host: host, Assets: []AssetView{}}
	if req.Engine != "" {
		if !validEngineName(req.Engine) {
			return nil, validationf("invalid engine name %q", req.Engine)
		}
		env, envErr := newAssetEnvStandalone(ctx, m, req.Engine, req.Offline, req.AllowUnsigned)
		if envErr != nil {
			// A catalog-known engine that is not installed can still list its
			// catalog descriptors with host compatibility.
			idx, idxErr := m.loadCatalogWithOfflineAllow(ctx, req.Offline || m.Offline, req.AllowUnsigned)
			if idxErr == nil && idx != nil && idx.Catalog != nil {
				if _, p, ok := findCatalogPluginLoose(idx.Catalog, req.Engine); ok {
					res.Engine = req.Engine
					if idx.Warnings != nil {
						res.Warnings = append(res.Warnings, idx.Warnings...)
					}
					descs, _ := catalogPluginDescriptorsForList(m, idx, p, req.Engine, "")
					for _, d := range descs {
						v := descriptorSelectionView(m, host, idx, req.Engine, d)
						if assetViewMatches(v, req, kinds) {
							res.Assets = append(res.Assets, v)
						}
					}
					return res, nil
				}
			}
			return nil, envErr
		}
		res.Engine = env.engine
		if err := validateListKinds(env, kinds); err != nil {
			return nil, err
		}
		if err := appendEngineAssetViews(m, env, res, req, kinds, false); err != nil {
			return nil, err
		}
		return res, nil
	}

	// Aggregate mode: installed ledgers plus catalog-known engines.
	idx, idxErr := m.loadCatalogWithOfflineAllow(ctx, req.Offline || m.Offline, req.AllowUnsigned)
	if idxErr != nil {
		res.Warnings = append(res.Warnings, "catalog unavailable: "+idxErr.Error())
	} else if idx != nil {
		res.Warnings = append(res.Warnings, idx.Warnings...)
	}
	names, lerr := ListLedgerNames(m.Paths)
	if lerr != nil {
		res.Warnings = append(res.Warnings, "ledger: "+lerr.Error())
	}
	installed := map[string]bool{}
	for _, n := range names {
		installed[n] = true
	}
	engineSet := map[string]bool{}
	for _, n := range names {
		engineSet[n] = true
	}
	if idx != nil && idx.Catalog != nil {
		keys := make([]string, 0, len(idx.Catalog.Plugins))
		for k := range idx.Catalog.Plugins {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			p := idx.Catalog.Plugins[k]
			engine := p.Engine
			if engine == "" {
				engine = k
			}
			if validEngineName(engine) {
				engineSet[engine] = true
			}
		}
	}
	engines := make([]string, 0, len(engineSet))
	for e := range engineSet {
		engines = append(engines, e)
	}
	sort.Strings(engines)
	for _, engine := range engines {
		if installed[engine] {
			env, envErr := newAssetEnvStandalone(ctx, m, engine, req.Offline, req.AllowUnsigned)
			if envErr == nil {
				// Aggregate listing cannot fail because one engine has an
				// unrelated kind or ledger issue.
				for _, d := range sortDescriptors(env.descriptors) {
					v := env.assetViewForDescriptor(d)
					if assetViewMatches(v, req, kinds) {
						if v.Engine == "" {
							v.Engine = engine
						}
						res.Assets = append(res.Assets, v)
					}
				}
				seen := map[string]bool{}
				for _, d := range env.descriptors {
					seen[d.ID] = true
				}
				var extra []AssetView
				for id, entry := range env.assetLedger.Assets {
					if entry == nil || seen[id] {
						continue
					}
					v := env.ledgerOnlyView(id, entry)
					if assetViewMatches(v, req, kinds) {
						v.Engine = engine
						extra = append(extra, v)
					}
				}
				sort.SliceStable(extra, func(i, j int) bool { return extra[i].ID < extra[j].ID })
				res.Assets = append(res.Assets, extra...)
				continue
			}
			res.Warnings = append(res.Warnings, "engine "+engine+": "+envErr.Error())
			// Best-effort ledger-only fallback for a broken installed plugin.
			if al, lerr := LoadAssetLedger(m.Paths, engine); lerr == nil && al != nil {
				lenv := &assetEnv{m: m, engine: engine, host: host, catalog: idx, assetLedger: al}
				var extra []AssetView
				for id, entry := range al.Assets {
					if entry == nil {
						continue
					}
					v := lenv.ledgerOnlyView(id, entry)
					if assetViewMatches(v, req, kinds) {
						v.Engine = engine
						extra = append(extra, v)
					}
				}
				sort.SliceStable(extra, func(i, j int) bool { return extra[i].ID < extra[j].ID })
				res.Assets = append(res.Assets, extra...)
			}
			continue
		}
		if idx == nil || idx.Catalog == nil {
			continue
		}
		key, p, ok := findCatalogPluginLoose(idx.Catalog, engine)
		if !ok {
			continue
		}
		descs, _ := catalogPluginDescriptorsForList(m, idx, p, key, "")
		for _, d := range descs {
			v := descriptorSelectionView(m, host, idx, engine, d)
			if assetViewMatches(v, req, kinds) {
				v.Engine = engine
				res.Assets = append(res.Assets, v)
			}
		}
	}
	return res, nil
}

func parseAssetKinds(raw string) map[string]bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	out := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		part = strings.ToLower(strings.TrimSpace(part))
		if part != "" {
			out[part] = true
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func validateListKinds(env *assetEnv, kinds map[string]bool) error {
	if len(kinds) == 0 {
		return nil
	}
	for kind := range kinds {
		if env.manifest == nil || env.manifest.Assets == nil {
			return validationf("engine %s has no asset kinds", env.engine)
		}
		found := false
		for declared := range env.manifest.Assets.Kinds {
			if strings.EqualFold(declared, kind) {
				found = true
				break
			}
		}
		if !found {
			return validationf("engine %s has no asset kind %q", env.engine, kind)
		}
	}
	return nil
}

func appendEngineAssetViews(m *Manager, env *assetEnv, res *AssetListResult, req AssetListRequest, kinds map[string]bool, perEngine bool) error {
	// Installed catalog assets.
	seen := map[string]bool{}
	for _, desc := range sortDescriptors(env.descriptors) {
		v := env.assetViewForDescriptor(desc)
		if !assetViewMatches(v, req, kinds) {
			continue
		}
		seen[desc.ID] = true
		res.Assets = append(res.Assets, v)
	}
	// Installed assets that disappeared from the catalog stay visible with a
	// warning; they are never silently dropped or removed.
	var extra []AssetView
	for id, entry := range env.assetLedger.Assets {
		if entry == nil || seen[id] {
			continue
		}
		v := env.ledgerOnlyView(id, entry)
		if !assetViewMatches(v, req, kinds) {
			continue
		}
		extra = append(extra, v)
	}
	sort.SliceStable(extra, func(i, j int) bool { return extra[i].ID < extra[j].ID })
	res.Assets = append(res.Assets, extra...)
	return nil
}

func assetViewMatches(v AssetView, req AssetListRequest, kinds map[string]bool) bool {
	if len(kinds) > 0 && !kinds[strings.ToLower(v.Kind)] {
		return false
	}
	if req.InstalledOnly && !v.Installed {
		return false
	}
	if req.CompatibleOnly && !v.Compatible {
		return false
	}
	if req.RecommendedOnly && !v.Recommended {
		return false
	}
	if lang := strings.TrimSpace(req.Language); lang != "" && !strings.EqualFold(strings.TrimSpace(v.Language), lang) {
		return false
	}
	if voice := strings.TrimSpace(req.Voice); voice != "" && !strings.EqualFold(strings.TrimSpace(v.Voice), voice) {
		return false
	}
	if q := strings.ToLower(strings.TrimSpace(req.Query)); q != "" {
		hay := []string{v.ID, v.Kind, v.DisplayName, v.Description, v.Language, v.Voice,
			v.AssetVersion, v.PluginVersion, v.License, v.LicenseClass, v.SourceURL, v.SourceRevision}
		hay = append(hay, v.Tags...)
		matched := false
		for _, s := range hay {
			if strings.Contains(strings.ToLower(s), q) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// catalogPluginDescriptorsForList returns descriptors applicable to the
// plugin's selected catalog version (or all descriptors when no version can be
// resolved) for catalog-only search/list views.
func catalogPluginDescriptorsForList(m *Manager, idx *IndexResult, p *CatalogPlugin, engine, installedVersion string) ([]CatalogAssetDescriptor, string) {
	if p == nil {
		return nil, ""
	}
	host := m.Version
	if m != nil && m.Host != nil {
		host = m.Version
	}
	version := ""
	if installedVersion != "" && p.Versions != nil {
		if _, ok := p.Versions[installedVersion]; ok {
			version = installedVersion
		}
	}
	if version == "" {
		if hp, err := m.hostProfile(); err == nil {
			if vstr, _, _ := selectPluginVersionForView(m, hp, engine, p); vstr != "" {
				version = vstr
			}
		}
	}
	if version == "" {
		version = latestCatalogVersion(p, host)
	}
	if version == "" && len(p.Versions) > 0 {
		vs := make([]string, 0, len(p.Versions))
		for v := range p.Versions {
			vs = append(vs, v)
		}
		sort.Strings(vs)
		version = vs[len(vs)-1]
	}
	manifest := &Manifest{SchemaVersion: ManifestSchemaVersion, Engine: engine, PluginVersion: version}
	return applicableAssetDescriptors(p.Assets, manifest, host), version
}

// VerifyAssets checks marker and tree digests for installed assets without
// mutating anything.
func VerifyAssets(ctx context.Context, m *Manager, req AssetVerifyRequest) (*AssetVerifyResult, error) {
	if m == nil {
		return nil, operationalf("nil plugin manager")
	}
	engine := strings.TrimSpace(req.Engine)
	if !validEngineName(engine) {
		return nil, validationf("invalid engine name %q", req.Engine)
	}
	ledger, ok, err := LoadLedger(m.Paths, engine)
	if err != nil {
		return nil, err
	}
	if !ok || ledger == nil || ledger.Active == "" {
		return nil, validationf("plugin %q is not installed", engine)
	}
	al, err := LoadAssetLedger(m.Paths, engine)
	if err != nil {
		return nil, err
	}
	if al == nil {
		al = cloneAssetLedger(nil, engine)
	}
	host, err := m.hostProfile()
	if err != nil {
		return nil, err
	}
	// Verification is read-only and must work offline: load the active
	// manifest directly instead of resolving the catalog.
	activeDir := versionDir(m, engine, ledger.Active)
	manifestPath := filepath.Join(activeDir, enginehost.PluginManifestFilename)
	manifestData, ferr := os.ReadFile(manifestPath)
	if ferr != nil {
		return nil, wrapErr(configedit.ExitOperational, "verify", ferr, "read installed manifest %s", manifestPath)
	}
	manifest, err := ParseManifest(manifestData)
	if err != nil {
		return nil, err
	}
	env := &assetEnv{m: m, engine: engine, manifest: manifest}
	if readableFile(m.Root) {
		rootState, rerr := LoadRootState(ctx, m.Root)
		if rerr != nil {
			return nil, rerr
		}
		env.rootState = rootState
	}
	env.configPath = configPathFor(m, env.rootState, engine)
	cfgData, cfgExists, cerr := readFileIfExists(env.configPath)
	if cerr != nil {
		return nil, cerr
	}
	env.cfgExists = cfgExists
	env.cfgData = cfgData
	env.cfgDoc = decodeConfigMap(cfgData)

	var ids []string
	if len(req.Assets) == 0 {
		for id := range al.Assets {
			ids = append(ids, id)
		}
		sort.Strings(ids)
	} else {
		seen := map[string]bool{}
		for _, raw := range req.Assets {
			id, ver, perr := descriptorParseID(raw)
			if perr != nil {
				return nil, perr
			}
			if seen[id] {
				return nil, usagef("asset %q specified more than once", id)
			}
			seen[id] = true
			entry := al.Assets[id]
			if entry == nil {
				return nil, validationf("asset %q is not installed for engine %s", id, engine)
			}
			if ver != "" && entry.AssetVersion != ver {
				return nil, validationf("asset %q is installed at version %s, not %s", id, entry.AssetVersion, ver)
			}
			ids = append(ids, id)
		}
		sort.Strings(ids)
	}
	res := &AssetVerifyResult{SchemaVersion: 1, Engine: engine, Host: host, OK: true, Assets: []AssetVerifyView{}}
	for _, id := range ids {
		entry := al.Assets[id]
		if entry == nil {
			continue
		}
		v := AssetVerifyView{ID: id, Kind: entry.Kind, Path: entry.Path}
		st, ierr := inspectAssetDirState(entry.Path, al, engine, entry.InstallPath)
		if ierr != nil {
			return nil, ierr
		}
		v.State = assetDirStateStatus(st)
		v.TreeDigest = st.TreeSHA256
		v.Files = st.Files
		v.Bytes = st.Bytes
		if !st.Valid || !st.Exists {
			v.OK = false
			v.Message = st.Reason
			if v.State == AssetStateAvailable || v.State == "" {
				v.State = AssetStateMissing
			}
			res.OK = false
			res.Assets = append(res.Assets, v)
			continue
		}
		v.OK = true
		v.State = "ok"
		if msg, warns := verifyAssetBindingAndLayout(env, entry); msg != "" {
			v.OK = false
			v.State = AssetStateModified
			v.Message = msg
			res.OK = false
		} else if len(warns) > 0 {
			v.Warnings = append(v.Warnings, warns...)
			res.Warnings = append(res.Warnings, warns...)
		}
		res.Assets = append(res.Assets, v)
	}
	res.Warnings = uniqueStrings(res.Warnings)
	return res, nil
}

// verifyAssetBindingAndLayout checks a healthy tree against the manifest
// layout and binding metadata. A structural or binding mismatch is fatal for
// the row; an explicit runtime config pointing away from the installed binding
// root is a non-fatal warning because the tree itself is still valid.
func verifyAssetBindingAndLayout(env *assetEnv, entry *AssetLedgerEntry) (string, []string) {
	if env.manifest == nil || env.manifest.Assets == nil {
		return "manifest does not declare asset kinds", nil
	}
	kind, ok := env.manifest.Assets.Kinds[entry.Kind]
	if !ok {
		return fmt.Sprintf("manifest does not declare asset kind %q", entry.Kind), nil
	}
	if entry.Binding.Root != kind.Binding.Root || entry.Binding.RuntimeKey != kind.Binding.RuntimeKey || entry.Binding.Path != entry.InstallPath {
		return "asset ledger binding metadata does not match the manifest asset kind", nil
	}
	desc := CatalogAssetDescriptor{
		ID: entry.ID, Kind: entry.Kind, InstallPath: entry.InstallPath,
		AssetVersion: entry.AssetVersion, DisplayName: entry.DisplayName,
		Language: entry.Language, Voice: entry.Voice,
	}
	art := CatalogArtifact{Layout: entry.Artifact.Layout}
	spec, lerr := env.effectiveLayout(desc, kind, art)
	if lerr != nil {
		return lerr.Error(), nil
	}
	if err := ValidateAssetTreeLayout(entry.Path, spec); err != nil {
		return err.Error(), nil
	}
	switch kind.Binding.Root {
	case BindingRootData:
		root := env.m.Paths.EngineDataDir(env.engine)
		target, err := AssetInstallTarget(root, entry.InstallPath)
		if err != nil {
			return err.Error(), nil
		}
		if filepath.Clean(target) != filepath.Clean(entry.Path) {
			return fmt.Sprintf("asset path %s does not match binding root destination %s", entry.Path, target), nil
		}
		if env.configKeyPresent(kind.Binding.RuntimeKey) {
			if raw, ok := lookupConfigValue(env.cfgDoc, kind.Binding.RuntimeKey); ok {
				if val, ok := raw.(string); ok && !configedit.SeedValueReplaceable(val) {
					if filepath.Clean(expandUserPath(val, env.m.Getenv)) != filepath.Clean(root) {
						return "", []string{fmt.Sprintf("asset %s is valid but runtime config %q=%q points away from its binding root %s; the engine may not use the installed data", entry.ID, kind.Binding.RuntimeKey, val, root)}
					}
				}
			}
		}
		return "", nil
	case BindingRootReqs:
		if _, reqOK := env.requirement(kind.Binding.Requirement); !reqOK {
			return fmt.Sprintf("binding requirement %q is not declared", kind.Binding.Requirement), nil
		}
		if !env.configKeyPresent(kind.Binding.RuntimeKey) {
			return "", nil
		}
		raw, ok := lookupConfigValue(env.cfgDoc, kind.Binding.RuntimeKey)
		if !ok {
			return "", nil
		}
		val, ok := raw.(string)
		if !ok || configedit.SeedValueReplaceable(val) {
			return "", nil
		}
		installedRoot := assetRootFromEntryPath(entry.Path, entry.InstallPath)
		if installedRoot == "" {
			return fmt.Sprintf("asset path %s is not inside its install path %s", entry.Path, entry.InstallPath), nil
		}
		configured := filepath.Clean(expandUserPath(val, env.m.Getenv))
		if configured != filepath.Clean(installedRoot) {
			return "", []string{fmt.Sprintf("asset %s is valid but runtime config %q=%q points away from its binding root %s; the engine may not use the installed data", entry.ID, kind.Binding.RuntimeKey, val, installedRoot)}
		}
		return "", nil
	default:
		return fmt.Sprintf("unsupported binding root %q", kind.Binding.Root), nil
	}
}

func assetRootFromEntryPath(entryPath, installPath string) string {
	cleanPath := filepath.Clean(entryPath)
	cleanInstall := filepath.Clean(filepath.FromSlash(installPath))
	if cleanInstall == "." || cleanInstall == "" {
		return ""
	}
	parts := strings.Split(filepath.ToSlash(cleanInstall), "/")
	root := cleanPath
	for range parts {
		root = filepath.Dir(root)
	}
	if root == "." || root == string(filepath.Separator) || root == "" {
		return ""
	}
	target, err := AssetInstallTarget(root, installPath)
	if err != nil || filepath.Clean(target) != cleanPath {
		return ""
	}
	return root
}

// ledgerOnlyView builds a view for an installed ledger entry that is not in
// the current catalog.
func (env *assetEnv) ledgerOnlyView(id string, e *AssetLedgerEntry) AssetView {
	req := e.Artifact.HostRequirements
	reqPtr := cloneHostRequirements(&req)
	v := AssetView{
		ID: id, Kind: e.Kind, DisplayName: e.DisplayName, AssetVersion: e.AssetVersion,
		PluginVersion: e.PluginVersion,
		Description:   "", Language: e.Language, Voice: e.Voice,
		License: e.License, LicenseURL: e.LicenseURL, LicenseClass: e.LicenseClass,
		SourceURL: e.SourceURL, SourceRevision: e.SourceRevision, BuildRecipe: e.BuildRecipe,
		Requires:    append([]string(nil), e.Requires...),
		InstallPath: e.InstallPath, Destination: e.Path, Path: e.Path,
		BindingRoot: e.Binding.Root, RuntimeKey: e.Binding.RuntimeKey,
		Size: e.Artifact.Size, Format: e.Artifact.Format, Variant: e.Artifact.Variant,
		HostRequirements: reqPtr,
		InstallOptions:   cloneAnyMap(e.InstallOptions),
	}
	if err := hostcompat.ValidateHostRequirements(req); err != nil {
		v.Compatible = false
		unmet := []string{"invalid host_requirements: " + err.Error()}
		v.Unmet = []hostcompat.Rejection{{Variant: e.Artifact.Variant, Order: 1, Unmet: unmet}}
	} else if unmet := hostcompat.UnmetConstraints(env.host, req); len(unmet) > 0 {
		v.Compatible = false
		v.Unmet = []hostcompat.Rejection{{Variant: e.Artifact.Variant, Order: 1, Unmet: unmet}}
	} else {
		v.Compatible = true
	}
	if len(v.Unmet) > 0 {
		v.Rejected = append([]hostcompat.Rejection(nil), v.Unmet...)
	} else {
		v.Rejected = []hostcompat.Rejection{{Variant: e.Artifact.Variant, Order: 1, Selected: true}}
	}
	if v.Compatible {
		v.Chosen = artifactView(CatalogArtifact{
			Variant: e.Artifact.Variant, OS: e.Artifact.OS, Arch: e.Artifact.Arch,
			URL: e.Artifact.URL, SHA256: e.Artifact.SHA256, Size: e.Artifact.Size,
			Format: e.Artifact.Format, HostRequirements: req,
		})
	}
	st, _ := inspectAssetDirState(e.Path, env.assetLedger, env.engine, e.InstallPath)
	v.Installed = st.Managed
	v.State = assetDirStateStatus(st)
	if st.Valid && st.Exists {
		v.State = AssetStateInstalled
	}
	if st.Reason != "" {
		v.Warnings = append(v.Warnings, st.Reason)
	}
	v.Warnings = append(v.Warnings, "asset is not present in the current catalog; installed files kept")
	for _, s := range e.Seeded {
		v.Seeds = append(v.Seeds, AssetSeedView{RuntimeKey: s.RuntimeKey, Value: s.Value, Applied: true})
	}
	return v
}

// selectionForInstall resolves explicit ids, selectors and recommended sets.
// Recommended sets filter host-incompatible descriptors; explicit or filtered
// selections keep them so planning fails with actionable unmet reasons before
// any download.
func selectionForInstall(env *assetEnv, req AssetInstallRequest, dry bool) ([]CatalogAssetDescriptor, error) {
	lang := strings.TrimSpace(req.Language)
	voice := strings.TrimSpace(req.Voice)
	kind := strings.TrimSpace(req.Kind)
	hasIDs := len(req.Assets) > 0
	if req.All && (req.AllOfKind || kind != "") {
		return nil, usagef("--all and --all-of-kind are mutually exclusive")
	}
	if req.AllOfKind && kind == "" {
		return nil, usagef("--all-of-kind requires --kind")
	}
	if hasIDs && (req.All || req.AllOfKind || kind != "" || lang != "" || voice != "" || req.RecommendedOnly) {
		return nil, usagef("explicit asset ids cannot be combined with --all, --kind, selectors or --recommended")
	}
	if req.RecommendedOnly && (req.All || req.AllOfKind) {
		return nil, usagef("recommended selection cannot be combined with --all or --all-of-kind")
	}
	if len(req.Assets) == 0 && !req.All && !req.AllOfKind && kind == "" && !req.RecommendedOnly && lang == "" && voice == "" {
		return nil, usagef("asset install requires asset ids, --all, --kind K, --language, --voice, or --recommended")
	}
	var out []CatalogAssetDescriptor
	switch {
	case hasIDs:
		seen := map[string]bool{}
		for _, raw := range req.Assets {
			id, ver, perr := descriptorParseID(raw)
			if perr != nil {
				return nil, perr
			}
			if seen[id] {
				return nil, usagef("asset %q specified more than once", id)
			}
			seen[id] = true
			desc, ok := env.descriptor(id)
			if !ok {
				return nil, validationf("asset %q is not in the catalog for engine %s", id, env.engine)
			}
			if ver != "" && desc.AssetVersion != ver {
				return nil, validationf("asset %q catalog version is %s, not %s", id, desc.AssetVersion, ver)
			}
			out = append(out, desc)
		}
	default:
		if kind != "" {
			if err := env.validateKindFilter(kind); err != nil {
				return nil, err
			}
		}
		for _, d := range env.descriptors {
			if req.RecommendedOnly && !d.Recommended {
				continue
			}
			if kind != "" && d.Kind != kind {
				continue
			}
			if lang != "" && !strings.EqualFold(strings.TrimSpace(d.Language), lang) {
				continue
			}
			if voice != "" && !strings.EqualFold(strings.TrimSpace(d.Voice), voice) {
				continue
			}
			if req.RecommendedOnly {
				compatible, cerr := env.descriptorCompatible(d, req.InstallOptions)
				if cerr != nil {
					return nil, cerr
				}
				if !compatible {
					continue
				}
			}
			out = append(out, d)
		}
	}
	_ = dry
	if len(out) == 0 && !req.RecommendedOnly {
		return nil, validationf("no assets selected")
	}
	return sortDescriptors(out), nil
}

func (env *assetEnv) validateKindFilter(kind string) error {
	if env.manifest != nil && env.manifest.Assets != nil {
		if _, ok := env.manifest.Assets.Kinds[kind]; !ok {
			return validationf("engine %s has no asset kind %q", env.engine, kind)
		}
		return nil
	}
	for _, d := range env.descriptors {
		if d.Kind == kind {
			return nil
		}
	}
	if len(env.descriptors) == 0 {
		if env.manifest == nil || env.manifest.Assets == nil {
			return validationf("engine %s has no asset kinds", env.engine)
		}
	}
	return validationf("engine %s has no asset kind %q", env.engine, kind)
}

// descriptorCompatible reports whether a recommended descriptor resolves its
// install options and has a host-compatible artifact. Option/kind errors are
// returned so malformed catalog metadata never silently hides a recommended
// asset; host incompatibility alone is reported as (false, nil).
func (env *assetEnv) descriptorCompatible(desc CatalogAssetDescriptor, provided map[string]string) (bool, error) {
	opts := map[string]any{}
	if env.manifest != nil && env.manifest.Assets != nil {
		k, err := env.kind(desc)
		if err != nil {
			return false, validationf("asset %s: %v", desc.ID, err)
		}
		opts, err = resolveInstallOptions(k, desc, provided)
		if err != nil {
			return false, validationf("asset %s: %v", desc.ID, err)
		}
	} else if len(provided) > 0 && !env.deferOptionValidation {
		return false, validationf("asset %s: engine %s has no asset kinds for install options", desc.ID, env.engine)
	} else {
		for k, v := range provided {
			opts[k] = v
		}
	}
	_, _, _, err := env.selectArtifact(desc, opts)
	if err == nil {
		return true, nil
	}
	var se *hostcompat.SelectionError
	if errors.As(err, &se) {
		return false, nil
	}
	return false, validationf("asset %s: %v", desc.ID, err)
}

type assetAction struct {
	desc          CatalogAssetDescriptor
	hasDesc       bool
	kind          ManifestAssetKind
	view          AssetView
	action        string
	options       map[string]any
	artifact      CatalogArtifact
	selection     *hostcompat.Selection
	layout        assetLayoutSpec
	root          string
	rootSrc       string
	target        string
	existing      *AssetLedgerEntry
	existed       bool
	exState       assetDirState
	seeds         []assetSeedEval
	stagedDir     string
	newEntry      *AssetLedgerEntry
	stagedDig     string
	stagedFls     int
	stagedByt     int64
	guardConflict bool
}

func (a *assetAction) mutating() bool {
	switch a.action {
	case "install", "update", "reinstall", "remove":
		return true
	default:
		return false
	}
}

func seedEvalViews(evals []assetSeedEval) (pending, skipped []AssetSeedView) {
	return splitSeedViews(evals)
}

func aggregateSeedViews(actions []*assetAction) (pending, skipped []AssetSeedView) {
	for _, a := range actions {
		p, s := seedEvalViews(a.seeds)
		pending = append(pending, p...)
		skipped = append(skipped, s...)
	}
	return
}

func (env *assetEnv) planInstallAction(desc CatalogAssetDescriptor, req AssetInstallRequest, dry bool) (*assetAction, error) {
	k, err := env.kind(desc)
	if err != nil {
		return nil, err
	}
	root, rootSrc, err := env.assetRoot(k)
	if err != nil {
		return nil, err
	}
	target, err := AssetInstallTarget(root, desc.InstallPath)
	if err != nil {
		return nil, err
	}
	existing := env.assetLedger.Assets[desc.ID]
	if existing != nil && filepath.Clean(existing.Path) != filepath.Clean(target) {
		return nil, conflictf("asset %s destination changed from %s to %s; remove and reinstall to relocate", desc.ID, existing.Path, target)
	}
	// Another asset ledger entry may already own this destination.
	if other := assetLedgerEntryForPath(env.assetLedger, target); other != nil && other.ID != desc.ID {
		return nil, conflictf("asset destination %s is already managed by asset %s", target, other.ID)
	}
	var st assetDirState
	if existing != nil {
		st, err = inspectAssetDirState(target, env.assetLedger, env.engine, desc.InstallPath)
		if err != nil {
			return nil, err
		}
	} else {
		st, err = inspectAssetDirState(target, nil, env.engine, desc.InstallPath)
		if err != nil {
			return nil, err
		}
		if st.Exists {
			return nil, conflictf("asset destination %s already exists and is unmanaged; refusing to overwrite", target)
		}
	}
	if existing != nil {
		if st.Conflict {
			return nil, conflictf("asset %s destination %s is in conflict: %s", desc.ID, target, st.Reason)
		}
		if st.Modified && !req.Force {
			return nil, conflictf("asset %s was modified (%s); use --force to reinstall", desc.ID, st.Reason)
		}
	}
	var opts map[string]any
	if existing != nil && len(existing.InstallOptions) > 0 && len(req.InstallOptions) == 0 {
		opts = cloneAnyMap(existing.InstallOptions)
	} else {
		opts, err = resolveInstallOptions(k, desc, req.InstallOptions)
		if err != nil {
			return nil, err
		}
	}
	art, sel, _, err := env.selectArtifact(desc, opts)
	if err != nil {
		var se *hostcompat.SelectionError
		if errors.As(err, &se) {
			return nil, wrapErr(configedit.ExitValidation, "asset", se, "select artifact for %s", desc.ID)
		}
		return nil, err
	}
	layout, err := env.effectiveLayout(desc, k, art)
	if err != nil {
		return nil, err
	}
	a := &assetAction{
		desc: desc, hasDesc: true, kind: k, action: "install", options: opts,
		artifact: art, selection: sel, layout: layout, root: root, rootSrc: rootSrc,
		target: target, existing: existing, existed: existing != nil, exState: st,
	}
	view := env.assetViewForDescriptor(desc)
	view.InstallOptions = cloneAnyMap(opts)
	view.Chosen = artifactView(art)
	view.Rejected = nil
	if sel != nil {
		view.Rejected = sel.Rejected
	}
	view.Variant, view.Format, view.Size = art.Variant, art.Format, art.Size
	view.Destination = target
	a.view = view
	if existing != nil {
		optsEqual := installOptionsEqual(existing.InstallOptions, opts)
		sameArtifact := existingArtifactEqual(existing, art) && existing.AssetVersion == desc.AssetVersion
		switch {
		case st.Valid && st.Exists && sameArtifact && optsEqual:
			a.action = "none"
			a.view.Message = "already installed; nothing to do"
		case sameArtifact && optsEqual:
			a.action = "reinstall"
		case optsEqual:
			a.action = "update"
		default:
			a.action = "reinstall"
		}
		// Seeds are an install event. Reinstalls, option changes and repairs
		// never re-apply seeds or touch runtime config.
		a.seeds = nil
	} else if !req.NoSeeds {
		a.seeds = env.evaluateSeeds(desc, k, opts, true)
	}
	// Pre-seed asset state for the plan view.
	applySeedViewsToView(&a.view, a.seeds)
	if existing != nil {
		switch a.action {
		case "update":
			a.view.Message = "update available"
		case "reinstall":
			a.view.Message = "reinstall with new install options"
		}
	}
	_ = dry
	return a, nil
}

// installOptionsEqual compares resolved install options while treating a
// nil map (as loaded from ledger entries without install_options) and an empty
// map (as resolved for kinds without options) as equivalent.
func installOptionsEqual(a, b map[string]any) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	return canonicalRaw(mustMarshal(a)) == canonicalRaw(mustMarshal(b))
}

func applySeedViewsToView(v *AssetView, evals []assetSeedEval) {
	p, s := seedEvalViews(evals)
	v.Seeds = p
	v.SeedsSkipped = s
}

// checkAssetSelection validates requires/conflicts/replaces across the planned
// selection and installed state. It returns ids of installed assets to remove
// because a selected asset replaces them.
func checkAssetSelection(env *assetEnv, selected []*assetAction) (replaced []string, err error) {
	selIDs := map[string]bool{}
	replaces := map[string]bool{}
	replacer := map[string]string{}
	for _, a := range selected {
		selIDs[a.desc.ID] = true
	}
	// Replaces checks use the complete selected set so declaration order does
	// not matter.
	for _, a := range selected {
		for _, r := range a.desc.Replaces {
			if selIDs[r] {
				return nil, validationf("asset %s replaces %s, which is also selected", a.desc.ID, r)
			}
			replaces[r] = true
			if _, seen := replacer[r]; !seen {
				replacer[r] = a.desc.ID
			}
		}
	}
	installedHealthy := map[string]bool{}
	for id, e := range env.assetLedger.Assets {
		if e == nil {
			continue
		}
		st, ierr := inspectAssetDirState(e.Path, env.assetLedger, env.engine, e.InstallPath)
		if ierr != nil {
			return nil, ierr
		}
		if st.Managed && st.Exists && !st.Conflict {
			installedHealthy[id] = true
		}
	}
	// Conflicts against installed assets and the selected set. Both sides of
	// the declaration are enforced when the installed asset descriptor is
	// available in the catalog.
	for _, a := range selected {
		for _, c := range a.desc.Conflicts {
			if c == a.desc.ID {
				continue
			}
			if selIDs[c] {
				return nil, validationf("asset %s conflicts with selected asset %s", a.desc.ID, c)
			}
			if _, ok := env.assetLedger.Assets[c]; ok && !replaces[c] {
				return nil, validationf("asset %s conflicts with installed asset %s", a.desc.ID, c)
			}
		}
		for installedID := range env.assetLedger.Assets {
			if installedID == a.desc.ID || replaces[installedID] || selIDs[installedID] {
				continue
			}
			installedDesc, ok := env.descriptor(installedID)
			if !ok {
				continue
			}
			for _, c := range installedDesc.Conflicts {
				if c == a.desc.ID {
					return nil, validationf("installed asset %s conflicts with selected asset %s", installedID, a.desc.ID)
				}
			}
		}
	}
	// Removing a replaced asset must not break another installed asset that
	// still requires it, unless that dependent is replaced too.
	replacedIDs := make([]string, 0, len(replacer))
	for r := range replacer {
		replacedIDs = append(replacedIDs, r)
	}
	sort.Strings(replacedIDs)
	for _, r := range replacedIDs {
		for id, e := range env.assetLedger.Assets {
			if e == nil || id == r || replaces[id] {
				continue
			}
			for _, req := range e.Requires {
				if req == r {
					return nil, validationf("asset %s requires %s, which is replaced by %s; remove or replace %s first", id, r, replacer[r], id)
				}
			}
		}
	}
	// Requires must already be installed (healthy) or part of this selection.
	for _, a := range selected {
		for _, r := range a.desc.Requires {
			if selIDs[r] {
				continue
			}
			if replacedSees(selected, r) {
				// If r is being replaced by something selected, accept only
				// when the replacement itself is selected and requires are
				// checked against it; keep strict to avoid silent gaps.
				return nil, validationf("asset %s requires %s, which is being replaced", a.desc.ID, r)
			}
			if !installedHealthy[r] {
				return nil, validationf("asset %s requires %s, which is not installed or selected", a.desc.ID, r)
			}
		}
	}
	// Replaced installed assets become remove actions in the same transaction.
	seen := map[string]bool{}
	for _, a := range selected {
		for _, r := range a.desc.Replaces {
			if seen[r] {
				continue
			}
			if _, ok := env.assetLedger.Assets[r]; ok {
				replaced = append(replaced, r)
				seen[r] = true
			}
		}
	}
	sort.Strings(replaced)
	return replaced, nil
}

func replacedSees(selected []*assetAction, id string) bool {
	for _, a := range selected {
		for _, r := range a.desc.Replaces {
			if r == id {
				return true
			}
		}
	}
	return false
}

func (env *assetEnv) planRemoveAction(id, op string, req AssetRemoveRequest) (*assetAction, error) {
	entry := env.assetLedger.Assets[id]
	if entry == nil {
		return nil, validationf("asset %q is not installed for engine %s", id, env.engine)
	}
	if env.manifest == nil || env.manifest.Assets == nil {
		return nil, conflictf("asset %s cannot be removed: engine %s manifest declares no asset kinds", id, env.engine)
	}
	k, ok := env.manifest.Assets.Kinds[entry.Kind]
	if !ok {
		return nil, conflictf("asset %s has kind %q, which is not declared by %s", id, entry.Kind, env.engine)
	}
	root, rootSrc, err := env.assetRoot(k)
	if err != nil {
		return nil, err
	}
	target, err := AssetInstallTarget(root, entry.InstallPath)
	if err != nil {
		return nil, err
	}
	if filepath.Clean(target) != filepath.Clean(entry.Path) {
		return nil, conflictf("ledger path %s for asset %s does not match binding root destination %s", entry.Path, id, target)
	}
	st, err := inspectAssetDirState(target, env.assetLedger, env.engine, entry.InstallPath)
	if err != nil {
		return nil, err
	}
	if st.Exists && !st.Managed {
		return nil, conflictf("asset destination %s is unmanaged; refusing to remove", target)
	}
	if st.Conflict {
		return nil, conflictf("asset %s destination %s is in conflict: %s", id, target, st.Reason)
	}
	if st.Modified && !req.Force {
		return nil, conflictf("asset %s was modified (%s); use --force to remove", id, st.Reason)
	}
	if st.Exists && !st.Valid && !req.Force {
		return nil, conflictf("asset %s is not in a clean installed state; use --force to remove", id)
	}
	// A seeded runtime value pointing into (or, on explicit remove, containing)
	// the removed tree requires --force. Config is never edited by asset remove.
	warnings, seedConflict := env.removeSeedWarnings(id, entry, k, target, op == OpAssetRemove)
	if seedConflict && op != OpAssetRemove {
		return nil, conflictf("%s; use --force to remove the asset without touching runtime config", strings.Join(warnings, "; "))
	}
	a := &assetAction{
		desc:    CatalogAssetDescriptor{ID: id, Kind: entry.Kind, InstallPath: entry.InstallPath, AssetVersion: entry.AssetVersion},
		hasDesc: env.descriptorExists(id), kind: k, action: "remove",
		root: root, rootSrc: rootSrc, target: target, existing: entry, existed: true, exState: st,
	}
	var view AssetView
	if desc, ok := env.descriptor(id); ok {
		view = env.assetViewForDescriptor(desc)
	} else {
		view = env.ledgerOnlyView(id, entry)
	}
	view.Warnings = append(view.Warnings, warnings...)
	a.view = view
	a.guardConflict = seedConflict
	_ = op
	return a, nil
}

// removeSeedWarnings evaluates recorded seed values and manifest seed rules
// against the ledger install options and current runtime config. Path seeds
// equal to/inside the target always conflict; ancestor path seeds conflict on
// explicit asset remove. Rule-derived values conflict while the current config
// still holds the seeded value.
func (env *assetEnv) removeSeedWarnings(id string, entry *AssetLedgerEntry, k ManifestAssetKind, target string, includeAncestor bool) ([]string, bool) {
	var warnings []string
	warned := map[string]bool{}
	add := func(key, msg string) {
		if key != "" && warned[key] {
			return
		}
		if key != "" {
			warned[key] = true
		}
		warnings = append(warnings, msg)
	}
	for _, s := range entry.Seeded {
		sv, ok := s.Value.(string)
		if !ok || strings.TrimSpace(sv) == "" {
			continue
		}
		equal, inside, ancestor := seedPathRelation(sv, target)
		if equal || inside || (includeAncestor && ancestor) {
			if ancestor {
				add(s.RuntimeKey, fmt.Sprintf("seeded runtime key %s points to %s, which contains the removed asset %s; runtime config was not changed", s.RuntimeKey, filepath.Clean(sv), target))
			} else {
				add(s.RuntimeKey, fmt.Sprintf("seeded runtime key still points into %s (runtime key %s); runtime config was not changed", target, s.RuntimeKey))
			}
		}
	}
	if includeAncestor {
		var desc CatalogAssetDescriptor
		if d, ok := env.descriptor(id); ok {
			desc = d
		} else {
			desc = CatalogAssetDescriptor{
				ID: id, Kind: entry.Kind, DisplayName: entry.DisplayName,
				Language: entry.Language, Voice: entry.Voice,
				AssetVersion: entry.AssetVersion, InstallPath: entry.InstallPath,
			}
		}
		for _, rule := range k.Seeds {
			val, ok, _ := seedRuleValue(rule, desc, entry.InstallOptions)
			if !ok {
				continue
			}
			if s, isStr := val.(string); isStr && strings.TrimSpace(s) != "" {
				equal, inside, ancestor := seedPathRelation(s, target)
				if equal || inside || ancestor {
					if ancestor {
						add(rule.RuntimeKey, fmt.Sprintf("seeded runtime key %s points to %s, which contains the removed asset %s; runtime config was not changed", rule.RuntimeKey, filepath.Clean(s), target))
					} else {
						add(rule.RuntimeKey, fmt.Sprintf("seeded runtime key %s still points into %s; runtime config was not changed", rule.RuntimeKey, target))
					}
					continue
				}
			}
			if cur, present := lookupConfigValue(env.cfgDoc, rule.RuntimeKey); present && configValuesEqual(cur, val) {
				add(rule.RuntimeKey, fmt.Sprintf("seeded runtime key %s is still set to %v; runtime config was not changed", rule.RuntimeKey, val))
			}
		}
	}
	return warnings, len(warnings) > 0
}

// lastCatalogProviderWarnings reports binding requirements for which removing
// removeSet leaves no healthy catalog provider and no usable fallback.
func (env *assetEnv) lastCatalogProviderWarnings(removeSet map[string]bool) ([]string, error) {
	before, err := env.installedCatalogProviders()
	if err != nil {
		return nil, err
	}
	if len(before) == 0 {
		return nil, nil
	}
	after := filterCatalogProviders(before, removeSet)
	var warnings []string
	reqIDs := make([]string, 0, len(before))
	for id := range before {
		reqIDs = append(reqIDs, id)
	}
	sort.Strings(reqIDs)
	for _, reqID := range reqIDs {
		if p, ok := after[reqID]; ok && len(p.AssetIDs) > 0 {
			continue
		}
		bp := before[reqID]
		req, ok := env.requirement(reqID)
		if !ok {
			continue
		}
		var removedID string
		for _, aid := range bp.AssetIDs {
			if removeSet[aid] {
				removedID = aid
				break
			}
		}
		entry := env.assetLedger.Assets[removedID]
		if entry == nil {
			continue
		}
		k, ok := env.manifest.Assets.Kinds[entry.Kind]
		if !ok {
			continue
		}
		if env.requirementFallbackUsable(req, k) {
			continue
		}
		warnings = append(warnings, fmt.Sprintf("removing asset %s removes the last healthy catalog provider for requirement %s; runtime config was not changed and the engine may fail init until data is provided", removedID, reqID))
	}
	return warnings, nil
}

func (env *assetEnv) descriptorExists(id string) bool {
	_, ok := env.descriptor(id)
	return ok
}

// InstallAssets installs selected catalog assets in one journaled transaction.
// Engine may be omitted only when explicit asset ids unambiguously identify
// one installed engine.
func InstallAssets(ctx context.Context, m *Manager, req AssetInstallRequest) (*AssetResult, error) {
	if m == nil {
		return nil, operationalf("nil plugin manager")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	req.Engine = strings.TrimSpace(req.Engine)
	if req.Engine == "" {
		var rerr error
		req.Engine, rerr = resolveUnambiguousAssetEngine(ctx, m, req)
		if rerr != nil {
			return nil, rerr
		}
	}
	var res *AssetResult
	err := m.withLock(ctx, func(svc *configedit.Service, rec *ReconcileResult) error {
		r, ierr := installAssetsLocked(ctx, m, svc, req)
		if ierr != nil {
			return ierr
		}
		res = r
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func installAssetsLocked(ctx context.Context, m *Manager, svc *configedit.Service, req AssetInstallRequest) (*AssetResult, error) {
	env, err := newAssetEnvStandalone(ctx, m, req.Engine, req.Offline, req.AllowUnsigned)
	if err != nil {
		return nil, err
	}
	return installAssetsWithEnv(ctx, m, svc, env, req)
}

func resolveUnambiguousAssetEngine(ctx context.Context, m *Manager, req AssetInstallRequest) (string, error) {
	if len(req.Assets) == 0 {
		return "", usagef("asset install requires an engine unless explicit asset ids are supplied")
	}
	if req.All || req.AllOfKind || strings.TrimSpace(req.Kind) != "" ||
		strings.TrimSpace(req.Language) != "" || strings.TrimSpace(req.Voice) != "" || req.RecommendedOnly {
		return "", usagef("asset install selectors require an engine")
	}
	want := make([]string, 0, len(req.Assets))
	for _, raw := range req.Assets {
		id, _, perr := descriptorParseID(raw)
		if perr != nil {
			return "", perr
		}
		want = append(want, id)
	}
	names, err := ListLedgerNames(m.Paths)
	if err != nil {
		return "", wrapErr(configedit.ExitOperational, "asset", err, "list installed plugins")
	}
	var matches []string
	for _, engine := range names {
		env, envErr := newAssetEnvStandalone(ctx, m, engine, req.Offline, req.AllowUnsigned)
		if envErr != nil {
			continue
		}
		ok := true
		for _, id := range want {
			if !env.descriptorExists(id) {
				ok = false
				break
			}
		}
		if ok {
			matches = append(matches, engine)
		}
	}
	sort.Strings(matches)
	switch len(matches) {
	case 0:
		return "", validationf("asset %q is not in the catalog for any installed engine", want[0])
	case 1:
		return matches[0], nil
	default:
		return "", usagef("asset ids match multiple engines (%s); specify the engine", strings.Join(matches, ", "))
	}
}

func installAssetsWithEnv(ctx context.Context, m *Manager, svc *configedit.Service, env *assetEnv, req AssetInstallRequest) (*AssetResult, error) {
	selectedDescs, err := selectionForInstall(env, req, req.DryRun)
	if err != nil {
		return nil, err
	}
	actions := make([]*assetAction, 0, len(selectedDescs))
	for _, desc := range selectedDescs {
		a, aerr := env.planInstallAction(desc, req, req.DryRun)
		if aerr != nil {
			return nil, aerr
		}
		actions = append(actions, a)
	}
	replaced, err := checkAssetSelection(env, actions)
	if err != nil {
		return nil, err
	}
	for _, a := range actions {
		if a == nil || a.action == "remove" {
			continue
		}
		if cerr := env.bindingConfigConflict(a.kind); cerr != nil {
			return nil, cerr
		}
	}
	excludeReplaced := map[string]bool{}
	for _, id := range replaced {
		excludeReplaced[id] = true
	}
	baseProviders, err := env.installedCatalogProviders()
	if err != nil {
		return nil, err
	}
	baseProviders = filterCatalogProviders(baseProviders, excludeReplaced)
	providers, err := env.selectedCatalogProviders(baseProviders, actions, excludeReplaced)
	if err != nil {
		return nil, err
	}
	var preflightReport *RequirementReport
	if env.manifest != nil && env.manifest.Runtime != nil {
		report, perr := PreflightRequirementsWithOptions(env.manifest, env.pluginDir, env.cfgData, m.Getenv, PreflightOptions{CatalogProviders: providers})
		if perr != nil {
			return nil, perr
		}
		preflightReport = report
	}
	var ordered []*assetAction
	for _, id := range replaced {
		ra, rerr := env.planRemoveAction(id, OpAssetInstall, reqForce(req.Force))
		if rerr != nil {
			return nil, rerr
		}
		ordered = append(ordered, ra)
	}
	ordered = append(ordered, actions...)
	res, err := executeAssetActions(ctx, m, svc, env, ordered, OpAssetInstall, "install", req.DryRun, req.Offline, req.NoReload, req.Force, req.freshJoin)
	if err != nil {
		return nil, err
	}
	if res != nil {
		if preflightReport != nil && (len(preflightReport.Requirements) > 0 || len(preflightReport.Missing) > 0) {
			res.Requirements = preflightReport
		}
		res.CatalogProviders = sortedCatalogProviders(providers)
	}
	return res, nil
}

// previewInstallAssets produces a dry-run plan for a plugin install that is
// not yet on disk. A resolved bundle supplies the manifest and template so the
// preview validates install options and evaluates seeds identically to a real
// install. Only when bundle metadata is genuinely unavailable does a fallback
// catalog-only plan defer option and seed validation with an explicit warning.
func previewInstallAssets(ctx context.Context, m *Manager, engine string, manifest *Manifest, pluginVersion string, template []byte, deferReason, pluginDir string, req AssetInstallRequest) (*AssetResult, error) {
	req.DryRun = true
	if manifest == nil {
		idx, err := m.loadCatalogWithOfflineAllow(ctx, req.Offline || m.Offline, req.AllowUnsigned)
		if err != nil {
			return nil, err
		}
		host, err := m.hostProfile()
		if err != nil {
			return nil, err
		}
		res := &AssetResult{SchemaVersion: 1, Engine: engine, Action: "install", DryRun: true, Host: host, Assets: []AssetActionView{}}
		var descs []CatalogAssetDescriptor
		if idx != nil && idx.Catalog != nil {
			if _, p, ok := findCatalogPluginLoose(idx.Catalog, engine); ok {
				filterManifest := manifest
				if filterManifest == nil && strings.TrimSpace(pluginVersion) != "" {
					filterManifest = &Manifest{SchemaVersion: ManifestSchemaVersion, PluginVersion: pluginVersion}
				}
				descs = applicableAssetDescriptors(p.Assets, filterManifest, m.Version)
			}
		}
		env := &assetEnv{m: m, engine: engine, descriptors: descs, host: host, deferOptionValidation: true}
		selected, err := selectionForInstall(env, req, true)
		if err != nil {
			return nil, err
		}
		opts := map[string]any{}
		for k, v := range req.InstallOptions {
			opts[k] = v
		}
		for _, desc := range selected {
			art, sel, _, aerr := env.selectArtifact(desc, opts)
			if aerr != nil {
				var se *hostcompat.SelectionError
				if errors.As(aerr, &se) {
					return nil, wrapErr(configedit.ExitValidation, "asset", se, "select artifact for %s", desc.ID)
				}
				return nil, aerr
			}
			state, cached, _ := cacheStateFor(m, art)
			v := baseDescriptorView(desc)
			artCompat, compatible, _ := applyDescriptorCompatibility(env, &v, desc, opts)
			if compatible {
				_ = artCompat
				state, cached, _ = cacheStateFor(m, artCompat)
				applyCacheState(m, &v, artCompat)
			}
			v.Size, v.Format, v.Variant = art.Size, art.Format, art.Variant
			v.Chosen = artifactView(art)
			v.CacheState, v.Cached = state, cached
			v.State = state
			v.Message = "would install"
			if len(opts) > 0 && len(req.InstallOptions) > 0 {
				v.InstallOptions = map[string]any{}
				for k := range req.InstallOptions {
					v.InstallOptions[k] = req.InstallOptions[k]
				}
			}
			if sel != nil {
				v.Rejected = sel.Rejected
			}
			if v.Unmet != nil {
				v.Rejected = append([]hostcompat.Rejection(nil), v.Unmet...)
			}
			res.Assets = append(res.Assets, AssetActionView{AssetView: v, Action: "install"})
		}
		res.Message = dryRunMessage("install", len(res.Assets))
		// Only show raw options when the manifest was unavailable to resolve
		// defaults, required fields and enum rules; the caller's warning
		// states that validation was deferred.
		if strings.TrimSpace(deferReason) == "" {
			deferReason = "bundle manifest was unavailable"
		}
		res.Warnings = append(res.Warnings, "dry-run preview: "+deferReason+"; install option validation, defaults, required options and seed evaluation were deferred")
		return res, nil
	}
	env, err := buildAssetEnv(ctx, m, engine, manifest, pluginVersion, template, req.Offline, req.AllowUnsigned)
	if err != nil {
		return nil, err
	}
	if env.pluginDir == "" {
		env.pluginDir = pluginDir
	}
	return installAssetsWithEnv(ctx, m, nil, env, req)
}

func reqForce(v bool) AssetRemoveRequest { return AssetRemoveRequest{Force: v} }

// UpdateAssets updates installed assets to their current catalog artifacts.
func UpdateAssets(ctx context.Context, m *Manager, req AssetUpdateRequest) (*AssetResult, error) {
	if m == nil {
		return nil, operationalf("nil plugin manager")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	dry := req.DryRun || req.Check
	if !req.All && len(req.Assets) == 0 {
		return nil, usagef("asset update requires asset ids or --all")
	}
	if req.All && len(req.Assets) > 0 {
		return nil, usagef("explicit asset ids cannot be combined with --all")
	}
	if req.All && !dry && !req.Yes {
		return nil, usagef("non-interactive asset update requires --yes")
	}
	var res *AssetResult
	err := m.withLock(ctx, func(svc *configedit.Service, rec *ReconcileResult) error {
		r, ierr := updateAssetsLocked(ctx, m, svc, req)
		if ierr != nil {
			return ierr
		}
		res = r
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func updateAssetsLocked(ctx context.Context, m *Manager, svc *configedit.Service, req AssetUpdateRequest) (*AssetResult, error) {
	dry := req.DryRun || req.Check
	env, err := newAssetEnvStandalone(ctx, m, req.Engine, req.Offline, req.AllowUnsigned)
	if err != nil {
		return nil, err
	}
	var ids []string
	if req.All {
		for id := range env.assetLedger.Assets {
			ids = append(ids, id)
		}
		sort.Strings(ids)
	} else {
		seen := map[string]bool{}
		for _, raw := range req.Assets {
			id, ver, perr := descriptorParseID(raw)
			if perr != nil {
				return nil, perr
			}
			if seen[id] {
				return nil, usagef("asset %q specified more than once", id)
			}
			seen[id] = true
			entry := env.assetLedger.Assets[id]
			if entry == nil {
				return nil, validationf("asset %q is not installed for engine %s", id, env.engine)
			}
			if ver != "" && entry.AssetVersion != ver {
				return nil, validationf("asset %q is installed at version %s, not %s", id, entry.AssetVersion, ver)
			}
			ids = append(ids, id)
		}
		sort.Strings(ids)
	}
	var actions []*assetAction
	var warnings []string
	for _, id := range ids {
		entry := env.assetLedger.Assets[id]
		if entry == nil {
			continue
		}
		desc, ok := env.descriptor(id)
		if !ok {
			var kind ManifestAssetKind
			if env.manifest != nil && env.manifest.Assets != nil {
				kind = env.manifest.Assets.Kinds[entry.Kind]
			}
			a := &assetAction{
				desc: CatalogAssetDescriptor{ID: id, Kind: entry.Kind, InstallPath: entry.InstallPath, AssetVersion: entry.AssetVersion},
				kind: kind, action: "none",
				root: "", target: entry.Path, existing: entry, existed: true,
				view: env.ledgerOnlyView(id, entry),
			}
			a.view.Message = "asset is not in the current catalog; kept"
			warnings = append(warnings, fmt.Sprintf("asset %s is not in the current catalog; kept installed", id))
			actions = append(actions, a)
			continue
		}
		a, aerr := env.planUpdateAction(desc, entry, req, dry)
		if aerr != nil {
			return nil, aerr
		}
		actions = append(actions, a)
	}
	if len(actions) == 0 {
		actions = []*assetAction{}
	}
	if err := env.validateUpdateRequires(actions); err != nil {
		return nil, err
	}
	// Update never seeds runtime config.
	for _, a := range actions {
		a.seeds = nil
	}
	r, xerr := executeAssetActions(ctx, m, svc, env, actions, OpAssetUpdate, "update", dry, req.Offline, req.NoReload, req.Force, nil)
	if xerr != nil {
		return nil, xerr
	}
	r.Warnings = append(warnings, r.Warnings...)
	return r, nil
}

func (env *assetEnv) planUpdateAction(desc CatalogAssetDescriptor, entry *AssetLedgerEntry, req AssetUpdateRequest, dry bool) (*assetAction, error) {
	k, err := env.kind(desc)
	if err != nil {
		return nil, err
	}
	root, rootSrc, err := env.assetRoot(k)
	if err != nil {
		return nil, err
	}
	target, err := AssetInstallTarget(root, desc.InstallPath)
	if err != nil {
		return nil, err
	}
	if filepath.Clean(target) != filepath.Clean(entry.Path) {
		return nil, conflictf("asset %s destination changed from %s to %s; remove and reinstall to relocate", desc.ID, entry.Path, target)
	}
	st, err := inspectAssetDirState(target, env.assetLedger, env.engine, entry.InstallPath)
	if err != nil {
		return nil, err
	}
	if st.Conflict {
		return nil, conflictf("asset %s destination %s is in conflict: %s", desc.ID, target, st.Reason)
	}
	if st.Modified && !req.Force {
		return nil, conflictf("asset %s was modified (%s); use --force to update", desc.ID, st.Reason)
	}
	opts := cloneAnyMap(entry.InstallOptions)
	if opts == nil {
		opts = map[string]any{}
	}
	art, sel, _, err := env.selectArtifact(desc, opts)
	if err != nil {
		var se *hostcompat.SelectionError
		if errors.As(err, &se) {
			return nil, wrapErr(configedit.ExitValidation, "asset", se, "select artifact for %s", desc.ID)
		}
		return nil, err
	}
	layout, err := env.effectiveLayout(desc, k, art)
	if err != nil {
		return nil, err
	}
	a := &assetAction{
		desc: desc, hasDesc: true, kind: k, action: "update", options: opts,
		artifact: art, selection: sel, layout: layout, root: root, rootSrc: rootSrc,
		target: target, existing: entry, existed: true, exState: st,
	}
	view := env.assetViewForDescriptor(desc)
	view.InstallOptions = cloneAnyMap(opts)
	view.Chosen = artifactView(art)
	if sel != nil {
		view.Rejected = sel.Rejected
	}
	view.Variant, view.Format, view.Size = art.Variant, art.Format, art.Size
	view.Destination = target
	a.view = view
	if existingArtifactEqual(entry, art) && entry.AssetVersion == desc.AssetVersion && st.Valid && st.Exists {
		a.action = "none"
		a.view.Message = "up to date"
	} else {
		a.action = "update"
		a.view.Message = "update available"
	}
	_ = dry
	return a, nil
}

// validateUpdateRequires ensures every descriptor requirement stays installed
// healthy or is selected for update in this transaction. Unchanged installed
// assets are still verified from their trees instead of trusting the ledger.
func (env *assetEnv) validateUpdateRequires(actions []*assetAction) error {
	healthy := map[string]bool{}
	selected := map[string]bool{}
	for _, a := range actions {
		if a == nil || !a.hasDesc {
			continue
		}
		switch a.action {
		case "update", "install", "reinstall":
			selected[a.desc.ID] = true
		case "none":
			if a.existing != nil {
				selected[a.desc.ID] = true
			}
		}
	}
	for id, entry := range env.assetLedger.Assets {
		if entry == nil || selected[id] {
			continue
		}
		st, err := inspectAssetDirState(entry.Path, env.assetLedger, env.engine, entry.InstallPath)
		if err != nil {
			return err
		}
		if st.Managed && st.Exists && st.Valid && !st.Conflict && !st.Modified {
			healthy[id] = true
		}
	}
	for _, a := range actions {
		if a == nil || !a.hasDesc {
			continue
		}
		for _, r := range a.desc.Requires {
			if selected[r] || healthy[r] {
				continue
			}
			return validationf("asset %s requires %s, which is not installed healthy or selected in this update", a.desc.ID, r)
		}
	}
	return nil
}

func normalizeArtifactLayoutPin(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil
	}
	return json.RawMessage(canonicalRaw(raw))
}

func existingArtifactEqual(e *AssetLedgerEntry, art CatalogArtifact) bool {
	return strings.EqualFold(e.Artifact.SHA256, art.SHA256) &&
		e.Artifact.Size == art.Size &&
		e.Artifact.Format == art.Format &&
		e.Artifact.Variant == art.Variant &&
		e.Artifact.OS == art.OS &&
		e.Artifact.Arch == art.Arch &&
		canonicalRaw(normalizeArtifactLayoutPin(e.Artifact.Layout)) == canonicalRaw(normalizeArtifactLayoutPin(art.Layout))
}

// RemoveAssets removes selected managed assets and their ledger entries.
func RemoveAssets(ctx context.Context, m *Manager, req AssetRemoveRequest) (*AssetResult, error) {
	if m == nil {
		return nil, operationalf("nil plugin manager")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if len(req.Assets) == 0 {
		return nil, usagef("asset remove requires at least one asset id")
	}
	var res *AssetResult
	err := m.withLock(ctx, func(svc *configedit.Service, rec *ReconcileResult) error {
		env, err := newAssetEnvStandalone(ctx, m, req.Engine, req.Offline, req.AllowUnsigned)
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		var ids []string
		for _, raw := range req.Assets {
			id, _, perr := descriptorParseID(raw)
			if perr != nil {
				return perr
			}
			if seen[id] {
				return usagef("asset %q specified more than once", id)
			}
			seen[id] = true
			if env.assetLedger.Assets[id] == nil {
				return validationf("asset %q is not installed for engine %s", id, env.engine)
			}
			ids = append(ids, id)
		}
		sort.Strings(ids)
		removeSet := map[string]bool{}
		for _, id := range ids {
			removeSet[id] = true
		}
		// Dependents: installed assets that require a removed asset.
		for {
			added := false
			for id, e := range env.assetLedger.Assets {
				if e == nil || removeSet[id] {
					continue
				}
				for _, r := range e.Requires {
					if removeSet[r] {
						if !req.Cascade {
							return validationf("asset %s requires %s; pass --cascade to remove dependent assets", id, r)
						}
						removeSet[id] = true
						added = true
						break
					}
				}
			}
			if !added {
				break
			}
		}
		for id := range removeSet {
			if !seen[id] {
				ids = append(ids, id)
			}
		}
		sort.Strings(ids)
		var actions []*assetAction
		byID := map[string]*assetAction{}
		for _, id := range ids {
			a, aerr := env.planRemoveAction(id, OpAssetRemove, req)
			if aerr != nil {
				return aerr
			}
			actions = append(actions, a)
			byID[id] = a
		}
		lastWarnings, lerr := env.lastCatalogProviderWarnings(removeSet)
		if lerr != nil {
			return lerr
		}
		if len(lastWarnings) > 0 {
			// Attach each last-provider warning to a removed action so dry-run
			// and forced results surface it consistently.
			for _, w := range lastWarnings {
				attached := false
				for _, id := range ids {
					if strings.Contains(w, "removing asset "+id+" ") {
						byID[id].view.Warnings = append(byID[id].view.Warnings, w)
						attached = true
						break
					}
				}
				if !attached && len(actions) > 0 {
					actions[0].view.Warnings = append(actions[0].view.Warnings, w)
				}
			}
		}
		var conflicts []string
		for _, a := range actions {
			if a.guardConflict {
				conflicts = append(conflicts, a.view.Warnings...)
			}
		}
		conflicts = append(conflicts, lastWarnings...)
		if len(conflicts) > 0 && !req.Force {
			return conflictf("%s; use --force to remove the asset without touching runtime config", strings.Join(uniqueStrings(conflicts), "; "))
		}
		r, xerr := executeAssetActions(ctx, m, svc, env, actions, OpAssetRemove, "remove", req.DryRun, req.Offline, req.NoReload, req.Force, nil)
		if xerr != nil {
			return xerr
		}
		res = r
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// executeAssetActions plans/writes the transaction for prepared actions.
func executeAssetActions(ctx context.Context, m *Manager, svc *configedit.Service, env *assetEnv, actions []*assetAction, op, cmd string, dry, offline, noReload, force bool, join *freshAssetJoin) (*AssetResult, error) {
	res := &AssetResult{
		SchemaVersion: 1, Engine: env.engine, Action: cmd, DryRun: dry,
		Host: env.host, Assets: []AssetActionView{},
	}
	// Aggregate warnings from planned views.
	for _, a := range actions {
		res.Warnings = append(res.Warnings, a.view.Warnings...)
	}
	// Collapse warnings.
	res.Warnings = uniqueStrings(res.Warnings)
	_ = offline

	// Fill planned result views and seeds.
	pendingSeeds, skippedSeeds := aggregateSeedViews(actions)
	// Build dry-run / no-op result now; mutation updates views below.
	var mutating []*assetAction
	for _, a := range actions {
		av := AssetActionView{AssetView: a.view, Action: a.action}
		if a.action == "none" {
			// Preserve plan state; for installed noop show installed.
			if a.existed {
				av.Installed = true
				av.State = AssetStateInstalled
			}
		}
		res.Assets = append(res.Assets, av)
		if a.mutating() {
			mutating = append(mutating, a)
		}
	}
	res.Seeds = append([]AssetSeedView(nil), pendingSeeds...)
	res.SeedsSkipped = append([]AssetSeedView(nil), skippedSeeds...)
	if dry || len(mutating) == 0 {
		res.Message = dryRunMessage(cmd, len(mutating))
		// In dry-run, pending seeds are not applied.
		for i := range res.Seeds {
			res.Seeds[i].Applied = false
		}
		return res, nil
	}
	// Untrusted catalogs must not feed downloads. Cached artifacts are also
	// refused because the catalog cannot authenticate their digests.
	needsDownload := false
	for _, a := range mutating {
		if a.action != "remove" {
			needsDownload = true
			break
		}
	}
	if needsDownload && !env.trust.Valid {
		return nil, validationf("refusing to install assets from an unsigned or unverified catalog")
	}

	var stagingDirs, rootDirs, configPathList []string
	var oldCreatedRoots []string
	cleanupStaging := func() {
		for _, d := range stagingDirs {
			_ = removeTreeSafely(d)
		}
	}
	cleanupCreatedRoots := func() {
		cleanupAssetRoots(uniqueStrings(append([]string(nil), oldCreatedRoots...)))
	}
	rollbackStage := func(cause error) error {
		if join != nil {
			svc.IDs = newDefaultResolver(m.Paths)
			if _, rerr := rollbackJournal(ctx, svc, m.Paths, join.journal); rerr != nil {
				return operationalf("asset %s failed (%v); rollback failed (%v); journal kept at %s for recovery", cmd, cause, rerr, m.Paths.PluginJournal())
			}
			join.rolledBack = true
		}
		cleanupStaging()
		cleanupCreatedRoots()
		return cause
	}
	if join != nil {
		join.taken = true
	}
	// Stage every install/update artifact before writing the journal.
	for _, a := range mutating {
		if a.action == "remove" || a.action == "none" {
			continue
		}
		// Verify host compatibility again before download.
		if unmet := hostcompat.UnmetConstraints(env.host, a.artifact.HostRequirements); len(unmet) > 0 {
			return nil, rollbackStage(validationf("asset %s artifact %s is not compatible with host %s: %s", a.desc.ID, a.artifact.Variant, env.host.Describe(), strings.Join(unmet, ", ")))
		}
		opts := m.downloadOptions()
		opts.Offline = offline || m.Offline
		opts.Label = a.desc.ID
		archive, _, derr := DownloadAsset(ctx, catalogAssetFromArtifact(a.artifact), opts)
		if derr != nil {
			return nil, rollbackStage(derr)
		}
		parent := filepath.Dir(a.target)
		rootExisted := assetPathExists(a.root)
		if mkErr := os.MkdirAll(parent, 0o700); mkErr != nil {
			return nil, rollbackStage(wrapErr(configedit.ExitOperational, "asset", mkErr, "create asset destination parent %s", parent))
		}
		if !rootExisted {
			oldCreatedRoots = append(oldCreatedRoots, a.root)
			rootDirs = append(rootDirs, a.root)
		} else {
			rootDirs = append(rootDirs, a.root)
		}
		ext, eerr := ExtractAssetArchiveWithLayout(archive, a.artifact.Format, parent, a.layout)
		if eerr != nil {
			return nil, rollbackStage(eerr)
		}
		a.stagedDir = ext.Dir
		stagingDirs = append(stagingDirs, ext.Dir)
		// Verify host compatibility again after staging.
		if unmet := hostcompat.UnmetConstraints(env.host, a.artifact.HostRequirements); len(unmet) > 0 {
			return nil, rollbackStage(validationf("staged asset %s artifact %s is not compatible with host %s: %s", a.desc.ID, a.artifact.Variant, env.host.Describe(), strings.Join(unmet, ", ")))
		}
		digest, files, size, tErr := computeAssetTreeDigest(ext.Dir)
		if tErr != nil {
			return nil, rollbackStage(wrapErr(configedit.ExitValidation, "asset", tErr, "verify staged asset tree for %s", a.desc.ID))
		}
		a.stagedDig, a.stagedFls, a.stagedByt = digest, files, size
	}
	// Build config seed edits for pending seeds in action order. Later seeds
	// for the same runtime key are skipped (first writer wins).
	var edits []configedit.Edit
	dupKeys := map[string]bool{}
	var selNames []string
	var selectedEdits []*assetSeedEval
	// We need pointers into actions' seed slices; store (action index, eval index).
	type seedRef struct{ ai, ei int }
	var refs []seedRef
	for ai, a := range mutating {
		if a.action == "remove" {
			continue
		}
		for ei := range a.seeds {
			ev := &a.seeds[ei]
			if ev.skipped {
				continue
			}
			if dupKeys[ev.view.RuntimeKey] {
				ev.skipped = true
				ev.reason = "key_present"
				ev.view.Reason = "key_present"
				continue
			}
			dupKeys[ev.view.RuntimeKey] = true
			edits = append(edits, EditSeedKey(env.engine, ev.view.RuntimeKey, ev.value, ev.tag))
			refs = append(refs, seedRef{ai, ei})
			selectedEdits = append(selectedEdits, ev)
			selNames = append(selNames, ev.view.RuntimeKey)
		}
	}
	_ = selectedEdits
	_ = selNames
	var cs *configedit.ChangeSet
	var configFile *configedit.FileChange
	if len(edits) > 0 {
		baseResolver := svc.IDs
		if baseResolver == nil {
			baseResolver = newDefaultResolver(m.Paths)
		}
		svc.IDs = stagedResolver{base: baseResolver, engine: env.engine, md: StagedMetadata(env.manifest, env.template)}
		plan, perr := svc.PlanWithOptions(ctx, edits, configedit.PlanOptions{})
		if perr != nil {
			return nil, rollbackStage(perr)
		}
		cs = plan
		if len(cs.Files) > 0 {
			fc := cs.Files[0]
			configFile = &fc
			configPathList = append(configPathList, fc.ResolvedPath)
		}
		outcomeByTag := map[string]configedit.SeedOutcome{}
		for _, o := range cs.SeedOutcomes {
			outcomeByTag[o.Tag] = o
		}
		for _, ref := range refs {
			ev := &mutating[ref.ai].seeds[ref.ei]
			o, ok := outcomeByTag[ev.tag]
			if !ok {
				ev.skipped = true
				ev.reason = "key_present"
				ev.view.Reason = "key_present"
				continue
			}
			ev.value = o.Value
			ev.view.Value = o.Value
			if o.Skipped || !o.Applied {
				ev.skipped = true
				ev.reason = o.Reason
				if ev.reason == "" {
					ev.reason = "key_present"
				}
				ev.view.Reason = ev.reason
			} else {
				ev.view.Applied = true
			}
		}
	} else {
		// Mark duplicate skipped seeds from pre-eval? handled above.
	}
	// Build ledger entries for staged actions now that seeds are known.
	stamp := NowStamp(m.Now)
	newLedger := cloneAssetLedger(env.assetLedger, env.engine)
	for _, a := range mutating {
		switch a.action {
		case "install", "update", "reinstall":
			e := &AssetLedgerEntry{
				ID: a.desc.ID, Kind: a.desc.Kind, AssetVersion: a.desc.AssetVersion,
				PluginVersion: env.pluginVersion, InstallOptions: cloneAnyMap(a.options),
				Artifact: AssetArtifactRecord{
					Variant: a.artifact.Variant, OS: a.artifact.OS, Arch: a.artifact.Arch,
					URL: a.artifact.URL, SHA256: strings.ToLower(a.artifact.SHA256),
					Size: a.artifact.Size, Format: a.artifact.Format,
					HostRequirements: a.artifact.HostRequirements,
					Layout:           normalizeArtifactLayoutPin(a.artifact.Layout),
				},
				Binding: AssetBindingRecord{
					Root: a.kind.Binding.Root, RuntimeKey: a.kind.Binding.RuntimeKey,
					Path: a.desc.InstallPath,
				},
				InstallPath: a.desc.InstallPath, Path: a.target,
				Requires: append([]string(nil), a.desc.Requires...),
				License:  a.desc.License, LicenseURL: a.desc.LicenseURL,
				LicenseClass: a.desc.LicenseClass, SourceURL: a.desc.SourceURL,
				SourceRevision: a.desc.SourceRevision, BuildRecipe: a.desc.BuildRecipe,
				DisplayName: a.desc.DisplayName, Language: a.desc.Language,
				Voice: a.desc.Voice, TreeDigest: a.stagedDig,
				Files: a.stagedFls, Bytes: a.stagedByt, InstalledAt: stamp,
				RootSource: a.rootSrc,
			}
			// Seeds are applied only when an asset is first installed. Preserve
			// provenance recorded by earlier transactions for surviving entries
			// even though reinstall/update does not re-apply them.
			if old := env.assetLedger.Assets[a.desc.ID]; old != nil && old.Kind == a.desc.Kind {
				e.Seeded = append(e.Seeded, old.Seeded...)
			}
			for ei := range a.seeds {
				ev := &a.seeds[ei]
				if !ev.skipped && ev.view.Applied {
					e.Seeded = append(e.Seeded, AssetSeedRecord{RuntimeKey: ev.view.RuntimeKey, Value: ev.value})
				}
			}
			a.newEntry = e
			upsertAssetLedgerEntry(newLedger, e)
		case "remove":
			delete(newLedger.Assets, a.desc.ID)
		}
	}
	if len(newLedger.Assets) == 0 {
		newLedger.Assets = map[string]*AssetLedgerEntry{}
	}
	// Write markers on staged trees with final entries.
	for _, a := range mutating {
		if a.action == "remove" || a.action == "none" || a.stagedDir == "" || a.newEntry == nil {
			continue
		}
		if err := writeAssetMarker(a.stagedDir, env.engine, a.newEntry); err != nil {
			return nil, rollbackStage(err)
		}
		if err := syncAssetTree(a.stagedDir); err != nil {
			return nil, rollbackStage(err)
		}
	}
	oldLedger := (*AssetLedger)(nil)
	if env.assetLedgerExists {
		oldLedger = cloneAssetLedger(env.assetLedger, env.engine)
	}
	// Build moves and journal.
	txn := newTxnID(m.Now)
	moves := make([]AssetJournalMove, 0, len(mutating))
	var targetDirs, backupDirs []string
	hasRemoved := false
	for i, a := range mutating {
		mv := AssetJournalMove{Target: a.target}
		switch a.action {
		case "remove":
			mv.Removed = true
			hasRemoved = true
			if a.exState.Exists {
				mv.HadOld = true
				mv.Backup = filepath.Join(filepath.Dir(a.target), ".voicego-asset-backup-"+txn+"-"+fmt.Sprint(i))
				backupDirs = append(backupDirs, mv.Backup)
			}
		default:
			mv.Staged = a.stagedDir
			if a.exState.Exists {
				mv.HadOld = true
				mv.Backup = filepath.Join(filepath.Dir(a.target), ".voicego-asset-backup-"+txn+"-"+fmt.Sprint(i))
				backupDirs = append(backupDirs, mv.Backup)
			}
		}
		moves = append(moves, mv)
		targetDirs = append(targetDirs, a.target)
	}
	now := NowStamp(m.Now)
	var j *PluginJournal
	if join != nil {
		j = join.journal
		j.AssetTxn = true
		j.AssetOp = op
		j.AssetPending = false
		j.OldAssetLedger = oldLedger
		j.NewAssetLedger = cloneAssetLedger(newLedger, env.engine)
		j.AssetStagingDirs = append([]string(nil), stagingDirs...)
		j.AssetTargetDirs = targetDirs
		j.AssetBackupDirs = backupDirs
		j.AssetRootDirs = uniqueStrings(append([]string(nil), rootDirs...))
		j.AssetMoves = moves
		j.State = JournalStateStaged
		j.UpdatedAt = now
	} else {
		j = &PluginJournal{
			SchemaVersion: PluginJournalSchemaVersion, ID: txn, Op: op, State: JournalStateStaged,
			CreatedAt: now, UpdatedAt: now, Engine: env.engine,
			AssetTxn: true, AssetOp: op,
			OldAssetLedger: oldLedger, NewAssetLedger: cloneAssetLedger(newLedger, env.engine),
			AssetStagingDirs: append([]string(nil), stagingDirs...),
			AssetTargetDirs:  targetDirs, AssetBackupDirs: backupDirs,
			AssetRootDirs: uniqueStrings(append([]string(nil), rootDirs...)),
			AssetMoves:    moves,
		}
	}
	if configFile != nil {
		if join != nil && j.ConfigPath != "" && filepath.Clean(j.ConfigPath) != filepath.Clean(configFile.ResolvedPath) {
			return nil, rollbackStage(operationalf("fresh install config %s cannot share transaction with asset config %s", j.ConfigPath, configFile.ResolvedPath))
		}
		if join != nil && j.ConfigPath != "" {
			// Preserve the earlier plugin-stage config as an accepted
			// intermediate state for crash recovery checks.
			j.ConfigIntermediate = append([]byte(nil), j.ConfigAfter...)
			j.ConfigIntermediateExisted = j.ConfigAfterExisted
		} else {
			j.ConfigPath = configFile.ResolvedPath
			j.ConfigExisted = configFile.Existed
			j.ConfigBefore = append([]byte(nil), configFile.Before...)
			j.ConfigModeBefore = uint32(configFile.Mode & 0o777)
		}
		j.ConfigAfter = append([]byte(nil), configFile.After...)
		j.ConfigAfterExisted = configFile.AfterExists && !configFile.Delete
	}
	if err := writePluginJournal(m.Paths, j); err != nil {
		return nil, rollbackStage(err)
	}
	journalActive := true
	compensate := func(cause error) error {
		if !journalActive {
			return cause
		}
		svc.IDs = newDefaultResolver(m.Paths)
		if _, rerr := rollbackJournal(ctx, svc, m.Paths, j); rerr != nil {
			return operationalf("asset %s failed (%v); rollback failed (%v); journal kept at %s for recovery", cmd, cause, rerr, m.Paths.PluginJournal())
		}
		journalActive = false
		if join != nil {
			join.rolledBack = true
		}
		cleanupCreatedRoots()
		return cause
	}
	if err := failpoint.Hit("pluginmgr.STAGED"); err != nil {
		return nil, compensate(err)
	}
	if hasRemoved {
		if err := failpoint.Hit("pluginmgr.before-trash-move"); err != nil {
			return nil, compensate(err)
		}
	}
	// Commit directory moves: old target -> backup, staged -> target.
	for _, mv := range moves {
		if mv.HadOld {
			if _, serr := os.Lstat(mv.Target); serr == nil {
				if rerr := os.Rename(mv.Target, mv.Backup); rerr != nil {
					return nil, compensate(wrapErr(configedit.ExitOperational, "asset", rerr, "backup existing asset %s", mv.Target))
				}
				_ = syncDir(filepath.Dir(mv.Target))
			} else if !errors.Is(serr, os.ErrNotExist) {
				return nil, compensate(wrapErr(configedit.ExitOperational, "asset", serr, "stat existing asset %s", mv.Target))
			} else {
				return nil, compensate(conflictf("asset destination %s disappeared during transaction", mv.Target))
			}
		}
		if !mv.Removed {
			if _, serr := os.Lstat(mv.Target); serr == nil {
				return nil, compensate(conflictf("asset destination %s appeared during transaction", mv.Target))
			} else if !errors.Is(serr, os.ErrNotExist) {
				return nil, compensate(wrapErr(configedit.ExitOperational, "asset", serr, "stat asset destination %s", mv.Target))
			}
			if rerr := os.Rename(mv.Staged, mv.Target); rerr != nil {
				return nil, compensate(wrapErr(configedit.ExitOperational, "asset", rerr, "commit asset %s", mv.Target))
			}
			_ = syncDir(filepath.Dir(mv.Target))
		}
	}
	if hasRemoved {
		if err := failpoint.Hit("pluginmgr.after-trash"); err != nil {
			return nil, compensate(err)
		}
	}
	if err := failpoint.Hit("pluginmgr.after-asset-move"); err != nil {
		return nil, compensate(err)
	}
	j.State = JournalStateActivating
	j.UpdatedAt = NowStamp(m.Now)
	if err := writePluginJournal(m.Paths, j); err != nil {
		return nil, compensate(err)
	}
	// Commit asset ledger.
	if len(newLedger.Assets) == 0 {
		if err := DeleteAssetLedger(m.Paths, env.engine); err != nil {
			return nil, compensate(err)
		}
	} else {
		if err := SaveAssetLedger(m.Paths, newLedger); err != nil {
			return nil, compensate(err)
		}
	}
	if err := failpoint.Hit("pluginmgr.after-ledger"); err != nil {
		return nil, compensate(err)
	}
	// Apply config seed transaction after ledger commit. A failure rolls the
	// config transaction back itself and compensates the asset transaction.
	if cs != nil && len(cs.Files) > 0 {
		cs.Command = "plugin asset " + cmd
		baseResolver := svc.IDs
		if baseResolver == nil || fmt.Sprintf("%T", baseResolver) != "pluginmgr.stagedResolver" {
			if baseResolver == nil {
				baseResolver = newDefaultResolver(m.Paths)
			}
			svc.IDs = stagedResolver{base: baseResolver, engine: env.engine, md: StagedMetadata(env.manifest, env.template)}
		}
		backupID, aerr := svc.ApplyLocked(ctx, cs, configedit.ApplyOptions{
			ActorUID: svc.ActorUID, Command: "plugin asset " + cmd, SkipPluginReconcile: true,
		})
		if aerr != nil {
			return nil, compensate(aerr)
		}
		j.ConfigBackupID = string(backupID)
		if configFile != nil {
			if data, exists, rerr := readFileIfExists(configFile.ResolvedPath); rerr == nil {
				_ = exists
				j.ConfigAfter = append([]byte(nil), data...)
				j.ConfigAfterExisted = exists
			}
		}
		if err := failpoint.Hit("pluginmgr.after-asset-config"); err != nil {
			return nil, compensate(err)
		}
		if err := failpoint.Hit("pluginmgr.after-config"); err != nil {
			return nil, compensate(err)
		}
	}
	// Finalize: journal state Finalizing, then cleanup backups/staging.
	j.State = JournalStateFinalizing
	j.UpdatedAt = NowStamp(m.Now)
	if err := writePluginJournal(m.Paths, j); err != nil {
		return nil, compensate(err)
	}
	if err := failpoint.Hit("pluginmgr.FINALIZING"); err != nil {
		return nil, compensate(err)
	}
	// Backups and any leftover staging directories are no longer needed.
	for _, d := range backupDirs {
		if d != "" {
			_ = removeTreeSafely(d)
		}
	}
	for _, d := range stagingDirs {
		if d != "" {
			if _, err := os.Lstat(d); err == nil {
				_ = removeTreeSafely(d)
			}
		}
	}
	if err := removePluginJournal(m.Paths); err != nil {
		return nil, compensate(err)
	}
	journalActive = false
	if join != nil {
		join.committed = true
	}
	_ = failpoint.Hit("pluginmgr.finalized")

	// Update result views/seeds to post-commit state.
	res.Changed = true
	res.Assets = res.Assets[:0]
	var pendingAfter, skippedAfter []AssetSeedView
	for _, a := range actions {
		av := AssetActionView{AssetView: a.view, Action: a.action}
		if a.action == "remove" {
			av.Installed = false
			av.State = AssetStateAvailable
			av.Path = ""
			av.Message = "removed"
		} else if a.action != "none" {
			av.Installed = true
			av.State = AssetStateInstalled
			av.Path = a.target
			av.Destination = a.target
			av.AssetVersion = a.desc.AssetVersion
			av.InstallOptions = cloneAnyMap(a.options)
			av.Chosen = artifactView(a.artifact)
			av.Variant, av.Format, av.Size = a.artifact.Variant, a.artifact.Format, a.artifact.Size
			if a.action == "install" {
				av.Message = "installed"
			} else if a.action == "update" {
				av.Message = "updated"
			}
			if a.newEntry != nil {
				av.Path = a.newEntry.Path
			}
		} else {
			if a.existed {
				av.Installed = true
				av.State = AssetStateInstalled
			}
			if a.view.Message != "" {
				av.Message = a.view.Message
			}
		}
		p, s := seedEvalViews(a.seeds)
		if a.action == "install" || a.action == "update" || a.action == "reinstall" {
			av.Seeds = p
			av.SeedsSkipped = s
			pendingAfter = append(pendingAfter, p...)
			skippedAfter = append(skippedAfter, s...)
		}
		res.Assets = append(res.Assets, av)
	}
	res.Seeds = pendingAfter
	res.SeedsSkipped = skippedAfter
	if cmd == "install" {
		res.Message = "installed asset selection"
	} else if cmd == "update" && len(actions) > 0 {
		res.Message = "asset update complete"
	} else if cmd == "remove" {
		res.Message = "removed asset selection"
	}
	if len(configPathList) > 0 {
		if join != nil {
			join.assetConfigPaths = uniqueStrings(configPathList)
		} else {
			res.Reload = m.reloadIfNeeded(ctx, noReload, ReloadReasons{ConfigPaths: uniqueStrings(configPathList)})
		}
	}
	_ = force
	return res, nil
}

func dryRunMessage(cmd string, n int) string {
	if n == 0 {
		return "no asset changes required"
	}
	switch cmd {
	case "remove":
		return fmt.Sprintf("would remove %d asset(s); no changes written", n)
	default:
		return fmt.Sprintf("would %s %d asset(s); no changes written", cmd, n)
	}
}

func uniqueStrings(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func assetPathExists(p string) bool {
	if p == "" {
		return false
	}
	_, err := os.Lstat(p)
	return err == nil
}

// cleanupAssetRoots removes empty nested directories under roots and then the
// roots themselves if empty. It never removes non-empty directories.
func cleanupAssetRoots(roots []string) {
	for _, root := range roots {
		if root == "" {
			continue
		}
		// Remove empty descendants bottom-up without following symlinks.
		var dirs []string
		_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.Type()&os.ModeSymlink != 0 {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				dirs = append(dirs, p)
			}
			return nil
		})
		for i := len(dirs) - 1; i >= 0; i-- {
			_ = os.Remove(dirs[i])
		}
	}
}

// assetPurgePlan is a read-only preflight of engine asset purge.
type assetPurgePlan struct {
	items    []assetPurgeItem
	warnings []string
}

type assetPurgeItem struct {
	entry    *AssetLedgerEntry
	exists   bool
	remove   bool
	keep     bool
	warnings []string
}

// AssetPurgeFilter limits a purge to explicit ids and/or a kind. Empty means
// all managed assets.
type AssetPurgeFilter struct {
	IDs  []string
	Kind string
}

// buildPurgeAssetEnv loads the manifest, binding config and host context needed
// by purge guards to reuse the same seed and last-provider checks as explicit
// asset removal. A missing active manifest degrades to ledger-only seed checks
// so removing a partially broken plugin remains possible.
func buildPurgeAssetEnv(ctx context.Context, m *Manager, engine string, al *AssetLedger) (*assetEnv, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	env := &assetEnv{m: m, engine: engine, assetLedger: al}
	if readableFile(m.Root) {
		st, err := LoadRootState(ctx, m.Root)
		if err != nil {
			return nil, err
		}
		env.rootState = st
	}
	env.configPath = configPathFor(m, env.rootState, engine)
	data, exists, err := readFileIfExists(env.configPath)
	if err != nil {
		return nil, err
	}
	env.cfgExists = exists
	env.cfgData = data
	ledger, ok, lerr := LoadLedger(m.Paths, engine)
	if lerr != nil {
		return nil, lerr
	}
	if ok && ledger != nil && ledger.Active != "" {
		activeDir := versionDir(m, engine, ledger.Active)
		manifestPath := filepath.Join(activeDir, enginehost.PluginManifestFilename)
		mdata, ferr := os.ReadFile(manifestPath)
		if ferr != nil && !errors.Is(ferr, os.ErrNotExist) {
			return nil, wrapErr(configedit.ExitOperational, "purge", ferr, "read installed manifest %s", manifestPath)
		}
		if ferr == nil {
			manifest, perr := ParseManifest(mdata)
			if perr != nil {
				return nil, perr
			}
			template, terr := readInstalledTemplate(activeDir, manifest)
			if terr != nil {
				return nil, wrapErr(configedit.ExitOperational, "purge", terr, "read installed config template for %s", engine)
			}
			env.manifest = manifest
			env.pluginVersion = manifest.PluginVersion
			env.template = template
		}
	}
	if !env.cfgExists {
		env.cfgData = env.template
	}
	env.cfgDoc = decodeConfigMap(env.cfgData)
	return env, nil
}

func planAssetPurge(env *assetEnv, al *AssetLedger, engine string, force bool, filter AssetPurgeFilter) (*assetPurgePlan, error) {
	plan := &assetPurgePlan{}
	if al == nil || len(al.Assets) == 0 {
		return plan, nil
	}
	explicit := map[string]bool{}
	for _, id := range filter.IDs {
		if strings.TrimSpace(id) == "" {
			continue
		}
		if al.Assets[id] == nil {
			return nil, validationf("asset %s is not installed for %s", id, engine)
		}
		explicit[id] = true
	}
	ids := make([]string, 0, len(al.Assets))
	for id := range al.Assets {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var conflicts []string
	for _, id := range ids {
		e := al.Assets[id]
		if e == nil {
			continue
		}
		if len(explicit) > 0 && !explicit[id] {
			continue
		}
		if filter.Kind != "" && e.Kind != filter.Kind {
			continue
		}
		if e.Path == "" {
			plan.items = append(plan.items, assetPurgeItem{entry: e, keep: true})
			plan.warnings = append(plan.warnings, fmt.Sprintf("asset %s has no path in the ledger; kept", id))
			continue
		}
		st, ierr := inspectAssetDirState(e.Path, al, engine, e.InstallPath)
		if ierr != nil {
			return nil, ierr
		}
		if st.Conflict {
			return nil, conflictf("asset %s is in conflict: %s", id, st.Reason)
		}
		if st.Exists && !st.Managed {
			// Unmanaged destinations are never touched; keep the ledger entry
			// so the path remains visible for inspection.
			plan.items = append(plan.items, assetPurgeItem{entry: e, exists: true, keep: true})
			plan.warnings = append(plan.warnings, fmt.Sprintf("asset destination %s is unmanaged; kept untouched", e.Path))
			continue
		}
		if st.Exists && !st.Valid && !force {
			return nil, conflictf("asset %s was modified (%s); use --force to purge", id, st.Reason)
		}
		var kind ManifestAssetKind
		if env != nil && env.manifest != nil && env.manifest.Assets != nil {
			kind = env.manifest.Assets.Kinds[e.Kind]
		}
		var itemWarnings []string
		if env != nil {
			seedWarnings, seedConflict := env.removeSeedWarnings(id, e, kind, e.Path, true)
			if len(seedWarnings) > 0 {
				itemWarnings = append(itemWarnings, seedWarnings...)
				plan.warnings = append(plan.warnings, seedWarnings...)
				if seedConflict {
					conflicts = append(conflicts, seedWarnings...)
				}
			}
		}
		plan.items = append(plan.items, assetPurgeItem{entry: e, exists: st.Exists, remove: true, warnings: itemWarnings})
	}
	if env != nil {
		removeSet := map[string]bool{}
		for _, it := range plan.items {
			if it.remove && it.entry != nil {
				removeSet[it.entry.ID] = true
			}
		}
		if len(removeSet) > 0 {
			lastWarnings, lerr := env.lastCatalogProviderWarnings(removeSet)
			if lerr != nil {
				return nil, lerr
			}
			for _, w := range lastWarnings {
				attached := false
				for i := range plan.items {
					it := &plan.items[i]
					if !it.remove || it.entry == nil {
						continue
					}
					if strings.Contains(w, "removing asset "+it.entry.ID+" ") {
						it.warnings = append(it.warnings, w)
						attached = true
						break
					}
				}
				if !attached {
					for i := range plan.items {
						if plan.items[i].remove {
							plan.items[i].warnings = append(plan.items[i].warnings, w)
							break
						}
					}
				}
			}
			plan.warnings = append(plan.warnings, lastWarnings...)
			conflicts = append(conflicts, lastWarnings...)
		}
	}
	plan.warnings = uniqueStrings(plan.warnings)
	if len(conflicts) > 0 && !force {
		return nil, conflictf("%s; use --force to purge the asset without touching runtime config", strings.Join(uniqueStrings(conflicts), "; "))
	}
	return plan, nil
}

func applyAssetPurge(ctx context.Context, m *Manager, engine string, plan *assetPurgePlan) ([]string, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	al, err := LoadAssetLedger(m.Paths, engine)
	if err != nil {
		return nil, err
	}
	if al == nil {
		al = cloneAssetLedger(nil, engine)
	}
	newLedger := cloneAssetLedger(al, engine)
	var roots []string
	for _, it := range plan.items {
		if !it.remove || it.entry == nil {
			continue
		}
		if it.exists {
			if err := removeTreeSafely(it.entry.Path); err != nil {
				return nil, err
			}
			_ = syncDir(filepath.Dir(it.entry.Path))
			roots = append(roots, filepath.Dir(it.entry.Path))
		}
		delete(newLedger.Assets, it.entry.ID)
	}
	if len(newLedger.Assets) == 0 {
		if err := DeleteAssetLedger(m.Paths, engine); err != nil {
			return nil, err
		}
	} else {
		if err := SaveAssetLedger(m.Paths, newLedger); err != nil {
			return nil, err
		}
	}
	cleanupAssetRoots(uniqueStrings(roots))
	return uniqueStrings(plan.warnings), nil
}

// PurgeAssets removes all unchanged managed assets for engine (used by plugin
// remove --purge). Modified assets conflict unless force. Unmanaged paths and
// existing runtime config are never touched.
func PurgeAssets(ctx context.Context, m *Manager, engine string, force bool) error {
	_, err := PurgeAssetTrees(ctx, m, engine, force, false)
	return err
}

// PurgeAssetTrees previews or executes a purge for one engine. Seeded runtime
// values pointing into a removed tree produce a warning and require force;
// runtime config is never edited.
func PurgeAssetTrees(ctx context.Context, m *Manager, engine string, force, dryRun bool) (*AssetResult, error) {
	return PurgeAssetTreesFiltered(ctx, m, engine, force, dryRun, AssetPurgeFilter{})
}

// PurgeAssetTreesFiltered previews or executes a filtered purge. Explicit ids
// and kind scope the purge; runtime config is never edited.
func PurgeAssetTreesFiltered(ctx context.Context, m *Manager, engine string, force, dryRun bool, filter AssetPurgeFilter) (*AssetResult, error) {
	if filter.IDs != nil && filter.Kind != "" {
		return nil, usagef("--asset cannot be combined with --asset-kind")
	}
	if m == nil {
		return nil, operationalf("nil plugin manager")
	}
	engine = strings.TrimSpace(engine)
	if !validEngineName(engine) {
		return nil, validationf("invalid engine name %q", engine)
	}
	al, err := LoadAssetLedger(m.Paths, engine)
	if err != nil {
		return nil, err
	}
	host, herr := m.hostProfile()
	if herr != nil {
		return nil, herr
	}
	res := &AssetResult{SchemaVersion: 1, Engine: engine, Action: "purge", DryRun: dryRun, Host: host, Assets: []AssetActionView{}}
	if al == nil || len(al.Assets) == 0 {
		res.Message = "no managed assets to purge"
		return res, nil
	}
	purgeEnv, eerr := buildPurgeAssetEnv(ctx, m, engine, al)
	if eerr != nil {
		return nil, eerr
	}
	plan, err := planAssetPurge(purgeEnv, al, engine, force, filter)
	if err != nil {
		return nil, err
	}
	if len(filter.IDs) > 0 || filter.Kind != "" {
		if len(plan.items) == 0 {
			res.Message = "no matching managed assets to purge"
			return res, nil
		}
	}
	res.Warnings = append(res.Warnings, plan.warnings...)
	for _, it := range plan.items {
		if it.entry == nil {
			continue
		}
		action := "none"
		msg := ""
		if it.keep {
			msg = "kept untouched"
		} else if it.remove {
			action = "remove"
		}
		view := AssetView{
			ID: it.entry.ID, Kind: it.entry.Kind, DisplayName: it.entry.DisplayName,
			AssetVersion: it.entry.AssetVersion, PluginVersion: it.entry.PluginVersion,
			License: it.entry.License, LicenseURL: it.entry.LicenseURL,
			LicenseClass: it.entry.LicenseClass, SourceURL: it.entry.SourceURL,
			SourceRevision: it.entry.SourceRevision, BuildRecipe: it.entry.BuildRecipe,
			InstallPath: it.entry.InstallPath, Destination: it.entry.Path, Path: it.entry.Path,
			InstallOptions: cloneAnyMap(it.entry.InstallOptions), State: AssetStateInstalled,
			Installed: true, Message: msg,
		}
		view.Warnings = append(view.Warnings, it.warnings...)
		res.Assets = append(res.Assets, AssetActionView{AssetView: view, Action: action})
	}
	if dryRun {
		res.Message = dryRunMessage("purge", 0)
		for _, av := range res.Assets {
			if av.Action == "remove" {
				res.Message = "would remove managed asset trees; no changes written"
				break
			}
		}
		return res, nil
	}
	if _, err := applyAssetPurge(ctx, m, engine, plan); err != nil {
		return nil, err
	}
	for i := range res.Assets {
		if res.Assets[i].Action == "remove" {
			res.Changed = true
			res.Assets[i].Installed = false
			res.Assets[i].State = AssetStateAvailable
			res.Assets[i].Path = ""
			res.Assets[i].Message = "purged"
		}
	}
	res.Message = "purged managed assets"
	return res, nil
}

// unused imports guard
var (
	_ = json.Marshal
	_ = bytes.Equal
	_ = time.Now
)

// infoAssetViews builds read-only asset views for plugin info.
func (m *Manager) infoAssetViews(engine string, idx *IndexResult, manifest *Manifest, pluginVersion string) (hostcompat.HostProfile, []AssetView, error) {
	if m == nil || manifest == nil {
		return hostcompat.HostProfile{}, nil, nil
	}
	host, err := m.hostProfile()
	if err != nil {
		return hostcompat.HostProfile{}, nil, err
	}
	al, err := LoadAssetLedger(m.Paths, engine)
	if err != nil {
		return host, nil, err
	}
	if al == nil {
		al = cloneAssetLedger(nil, engine)
	}
	env := &assetEnv{m: m, engine: engine, manifest: manifest, pluginVersion: pluginVersion, host: host, assetLedger: al, catalog: idx}
	if idx != nil {
		env.trust = idx.AssetTrust()
		if idx.Catalog != nil {
			if _, p, ok := findCatalogPluginLoose(idx.Catalog, engine); ok {
				env.pluginCatalog = p
				env.descriptors = p.Assets
			}
		}
	}
	if err := ValidatePluginAssetsAgainstManifest(env.descriptors, manifest, "engine "+engine, m.Version); err != nil {
		return host, nil, err
	}
	env.descriptors = applicableAssetDescriptors(env.descriptors, manifest, m.Version)
	views := []AssetView{}
	seen := map[string]bool{}
	for _, d := range sortDescriptors(env.descriptors) {
		v := env.assetViewForDescriptor(d)
		if entry, ok := env.assetLedger.Assets[d.ID]; ok && entry != nil {
			if st, ierr := inspectAssetDirState(entry.Path, env.assetLedger, env.engine, entry.InstallPath); ierr == nil && st.Managed && st.Valid {
				v.Installed = true
				v.State = AssetStateInstalled
			}
		}
		views = append(views, v)
		seen[d.ID] = true
	}
	var extra []AssetView
	for id, e := range env.assetLedger.Assets {
		if e == nil || seen[id] {
			continue
		}
		extra = append(extra, env.ledgerOnlyView(id, e))
	}
	sort.SliceStable(extra, func(i, j int) bool { return extra[i].ID < extra[j].ID })
	views = append(views, extra...)
	return host, views, nil
}
