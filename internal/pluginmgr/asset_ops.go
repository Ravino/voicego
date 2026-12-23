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
	"voicego/internal/testutil/failpoint"
)

// AssetListRequest lists catalog and installed assets for one engine.
type AssetListRequest struct {
	Engine        string
	Kind          string
	InstalledOnly bool
	Offline       bool
}

// AssetInstallRequest installs one or more catalog assets.
type AssetInstallRequest struct {
	Engine          string
	Assets          []string
	All             bool
	AllOfKind       bool
	Kind            string
	RecommendedOnly bool
	InstallOptions  map[string]string
	DryRun          bool
	Yes             bool
	Offline         bool
	AllowUnsigned   bool
	NoReload        bool
	Force           bool
	NoSeeds         bool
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
	ID         string `json:"id"`
	Path       string `json:"path"`
	State      string `json:"state"`
	OK         bool   `json:"ok"`
	Message    string `json:"message,omitempty"`
	TreeDigest string `json:"tree_digest,omitempty"`
	Files      int    `json:"files,omitempty"`
	Bytes      int64  `json:"bytes,omitempty"`
}

// AssetVerifyResult is the JSON envelope for asset verify.
type AssetVerifyResult struct {
	SchemaVersion int                    `json:"schema_version"`
	Engine        string                 `json:"engine"`
	Host          hostcompat.HostProfile `json:"host"`
	OK            bool                   `json:"ok"`
	Assets        []AssetVerifyView      `json:"assets"`
}

// ListAssets returns catalog asset views and installed-only ledger entries.
func ListAssets(ctx context.Context, m *Manager, req AssetListRequest) (*AssetListResult, error) {
	if m == nil {
		return nil, operationalf("nil plugin manager")
	}
	env, err := newAssetEnvStandalone(ctx, m, req.Engine, req.Offline, false)
	if err != nil {
		return nil, err
	}
	if req.Kind != "" {
		if env.manifest == nil || env.manifest.Assets == nil {
			return nil, validationf("engine %s has no asset kinds", env.engine)
		}
		if _, ok := env.manifest.Assets.Kinds[req.Kind]; !ok {
			return nil, validationf("engine %s has no asset kind %q", env.engine, req.Kind)
		}
	}
	res := &AssetListResult{SchemaVersion: 1, Engine: env.engine, Host: env.host, Assets: []AssetView{}}
	descs := sortDescriptors(env.descriptors)
	seen := map[string]bool{}
	for _, desc := range descs {
		if req.Kind != "" && desc.Kind != req.Kind {
			continue
		}
		v := env.assetViewForDescriptor(desc)
		// An installed asset remains installed even if the current catalog
		// cannot select an artifact for this host.
		if entry, ok := env.assetLedger.Assets[desc.ID]; ok && entry != nil {
			if st, ierr := inspectAssetDirState(entry.Path, env.assetLedger, env.engine, entry.InstallPath); ierr == nil {
				if st.Managed && st.Valid {
					v.Installed = true
					v.State = AssetStateInstalled
					v.Message = ""
				}
			}
		}
		if req.InstalledOnly && !v.Installed {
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
		if req.Kind != "" && entry.Kind != req.Kind {
			continue
		}
		v := env.ledgerOnlyView(id, entry)
		if req.InstalledOnly && !v.Installed {
			continue
		}
		extra = append(extra, v)
	}
	sort.SliceStable(extra, func(i, j int) bool { return extra[i].ID < extra[j].ID })
	res.Assets = append(res.Assets, extra...)
	return res, nil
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
		v := AssetVerifyView{ID: id, Path: entry.Path}
		st, ierr := inspectAssetDirState(entry.Path, al, engine, entry.InstallPath)
		if ierr != nil {
			return nil, ierr
		}
		v.State = assetDirStateStatus(st)
		v.TreeDigest = st.TreeSHA256
		v.Files = st.Files
		v.Bytes = st.Bytes
		if st.Valid && st.Exists {
			v.OK = true
			v.State = "ok"
		} else {
			v.OK = false
			v.Message = st.Reason
			if v.State == AssetStateAvailable || v.State == "" {
				v.State = AssetStateMissing
			}
			res.OK = false
		}
		res.Assets = append(res.Assets, v)
	}
	return res, nil
}

// ledgerOnlyView builds a view for an installed ledger entry that is not in
// the current catalog.
func (env *assetEnv) ledgerOnlyView(id string, e *AssetLedgerEntry) AssetView {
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
		InstallOptions: cloneAnyMap(e.InstallOptions),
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

// selectionForInstall resolves explicit ids or --all/--kind --all-of-kind.
func selectionForInstall(env *assetEnv, req AssetInstallRequest, dry bool) ([]CatalogAssetDescriptor, error) {
	if req.All && req.AllOfKind {
		return nil, usagef("--all and --all-of-kind are mutually exclusive")
	}
	if req.Kind != "" && !req.AllOfKind {
		return nil, usagef("--kind requires --all-of-kind")
	}
	if req.AllOfKind && strings.TrimSpace(req.Kind) == "" {
		return nil, usagef("--all-of-kind requires --kind")
	}
	if len(req.Assets) > 0 && (req.All || req.AllOfKind) {
		return nil, usagef("explicit asset ids cannot be combined with --all or --all-of-kind")
	}
	if len(req.Assets) == 0 && !req.All && !req.AllOfKind && !req.RecommendedOnly {
		return nil, usagef("asset install requires asset ids, --all, or --kind K --all-of-kind")
	}
	if req.RecommendedOnly && (req.All || req.AllOfKind) {
		return nil, usagef("recommended selection cannot be combined with --all or --all-of-kind")
	}
	var out []CatalogAssetDescriptor
	switch {
	case len(req.Assets) > 0:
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
	case req.All:
		out = append(out, env.descriptors...)
	case req.AllOfKind:
		if env.manifest == nil || env.manifest.Assets == nil {
			return nil, validationf("engine %s has no asset kinds", env.engine)
		}
		if _, ok := env.manifest.Assets.Kinds[req.Kind]; !ok {
			return nil, validationf("engine %s has no asset kind %q", env.engine, req.Kind)
		}
		for _, d := range env.descriptors {
			if d.Kind == req.Kind {
				out = append(out, d)
			}
		}
	case req.RecommendedOnly:
		for _, d := range env.descriptors {
			if d.Recommended {
				out = append(out, d)
			}
		}
	}
	if (req.All || req.AllOfKind || req.RecommendedOnly) && len(out) > 0 && !dry && !req.Yes {
		return nil, usagef("non-interactive asset selection requires --yes")
	}
	if len(out) == 0 && !req.RecommendedOnly {
		return nil, validationf("no assets selected")
	}
	return sortDescriptors(out), nil
}

type assetAction struct {
	desc      CatalogAssetDescriptor
	hasDesc   bool
	kind      ManifestAssetKind
	view      AssetView
	action    string
	options   map[string]any
	artifact  CatalogArtifact
	selection *hostcompat.Selection
	layout    assetLayoutSpec
	root      string
	rootSrc   string
	target    string
	existing  *AssetLedgerEntry
	existed   bool
	exState   assetDirState
	seeds     []assetSeedEval
	stagedDir string
	newEntry  *AssetLedgerEntry
	stagedDig string
	stagedFls int
	stagedByt int64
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
		optsEqual := canonicalRaw(mustMarshal(existing.InstallOptions)) == canonicalRaw(mustMarshal(opts))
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
	// A seeded runtime value pointing into the removed tree requires --force.
	// Config is never edited by asset remove.
	var warnings []string
	conflictSeed := false
	for _, s := range entry.Seeded {
		if sv, ok := s.Value.(string); ok {
			vp := filepath.Clean(sv)
			if vp == filepath.Clean(target) || strings.HasPrefix(vp, filepath.Clean(target)+string(os.PathSeparator)) {
				msg := fmt.Sprintf("seeded runtime key %s still points into %s; runtime config was not changed", s.RuntimeKey, target)
				warnings = append(warnings, msg)
				if !req.Force {
					conflictSeed = true
				}
			}
		}
	}
	if conflictSeed {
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
	_ = op
	return a, nil
}

func (env *assetEnv) descriptorExists(id string) bool {
	_, ok := env.descriptor(id)
	return ok
}

// InstallAssets installs selected catalog assets in one journaled transaction.
func InstallAssets(ctx context.Context, m *Manager, req AssetInstallRequest) (*AssetResult, error) {
	if m == nil {
		return nil, operationalf("nil plugin manager")
	}
	if ctx == nil {
		ctx = context.Background()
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
	var ordered []*assetAction
	for _, id := range replaced {
		ra, rerr := env.planRemoveAction(id, OpAssetInstall, reqForce(req.Force))
		if rerr != nil {
			return nil, rerr
		}
		ordered = append(ordered, ra)
	}
	ordered = append(ordered, actions...)
	return executeAssetActions(ctx, m, svc, env, ordered, OpAssetInstall, "install", req.DryRun, req.Offline, req.NoReload, req.Force)
}

// previewInstallAssets produces a dry-run plan for a plugin install that is
// not yet on disk. A local bundle supplies the manifest; catalog-only plans
// show catalog selection/licensing without manifest-derived destinations.
func previewInstallAssets(ctx context.Context, m *Manager, engine string, manifest *Manifest, pluginVersion string, template []byte, req AssetInstallRequest) (*AssetResult, error) {
	req.DryRun = true
	if manifest == nil || manifest.Assets == nil {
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
		env := &assetEnv{m: m, engine: engine, descriptors: descs, host: host}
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
			v := AssetView{
				ID: desc.ID, Kind: desc.Kind, DisplayName: desc.DisplayName,
				AssetVersion: desc.AssetVersion, PluginVersion: desc.RequiresPlugin,
				Recommended: desc.Recommended, Description: desc.Description,
				Language: desc.Language, Voice: desc.Voice, Tags: append([]string(nil), desc.Tags...),
				License: desc.License, LicenseURL: desc.LicenseURL, LicenseClass: desc.LicenseClass,
				SourceURL: desc.SourceURL, SourceRevision: desc.SourceRevision, BuildRecipe: desc.BuildRecipe,
				Requires:    append([]string(nil), desc.Requires...),
				Conflicts:   append([]string(nil), desc.Conflicts...),
				Replaces:    append([]string(nil), desc.Replaces...),
				InstallPath: desc.InstallPath,
				Size:        art.Size, Format: art.Format, Variant: art.Variant,
				Chosen: artifactView(art), CacheState: state, Cached: cached,
				State: state, Message: "would install",
			}
			if len(opts) > 0 && len(req.InstallOptions) > 0 {
				v.InstallOptions = map[string]any{}
				for k := range req.InstallOptions {
					v.InstallOptions[k] = req.InstallOptions[k]
				}
			}
			if sel != nil {
				v.Rejected = sel.Rejected
			}
			res.Assets = append(res.Assets, AssetActionView{AssetView: v, Action: "install"})
		}
		res.Message = dryRunMessage("install", len(res.Assets))
		return res, nil
	}
	env, err := buildAssetEnv(ctx, m, engine, manifest, pluginVersion, template, req.Offline, req.AllowUnsigned)
	if err != nil {
		return nil, err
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
	// Update never seeds runtime config.
	for _, a := range actions {
		a.seeds = nil
	}
	r, xerr := executeAssetActions(ctx, m, svc, env, actions, OpAssetUpdate, "update", dry, req.Offline, req.NoReload, req.Force)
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

func existingArtifactEqual(e *AssetLedgerEntry, art CatalogArtifact) bool {
	return strings.EqualFold(e.Artifact.SHA256, art.SHA256) &&
		e.Artifact.Size == art.Size &&
		e.Artifact.Format == art.Format &&
		e.Artifact.Variant == art.Variant &&
		e.Artifact.OS == art.OS &&
		e.Artifact.Arch == art.Arch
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
		for _, id := range ids {
			a, aerr := env.planRemoveAction(id, OpAssetRemove, req)
			if aerr != nil {
				return aerr
			}
			actions = append(actions, a)
		}
		r, xerr := executeAssetActions(ctx, m, svc, env, actions, OpAssetRemove, "remove", req.DryRun, req.Offline, req.NoReload, req.Force)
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
func executeAssetActions(ctx context.Context, m *Manager, svc *configedit.Service, env *assetEnv, actions []*assetAction, op, cmd string, dry, offline, noReload, force bool) (*AssetResult, error) {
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
		cleanupStaging()
		cleanupCreatedRoots()
		return cause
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
	j := &PluginJournal{
		SchemaVersion: PluginJournalSchemaVersion, ID: txn, Op: op, State: JournalStateStaged,
		CreatedAt: now, UpdatedAt: now, Engine: env.engine,
		AssetTxn: true, AssetOp: op,
		OldAssetLedger: oldLedger, NewAssetLedger: cloneAssetLedger(newLedger, env.engine),
		AssetStagingDirs: append([]string(nil), stagingDirs...),
		AssetTargetDirs:  targetDirs, AssetBackupDirs: backupDirs,
		AssetRootDirs: uniqueStrings(append([]string(nil), rootDirs...)),
		AssetMoves:    moves,
	}
	if configFile != nil {
		j.ConfigPath = configFile.ResolvedPath
		j.ConfigExisted = configFile.Existed
		j.ConfigBefore = append([]byte(nil), configFile.Before...)
		j.ConfigAfter = append([]byte(nil), configFile.After...)
		j.ConfigAfterExisted = configFile.AfterExists && !configFile.Delete
		j.ConfigModeBefore = uint32(configFile.Mode & 0o777)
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
		res.Reload = m.reloadIfNeeded(ctx, noReload, ReloadReasons{ConfigPaths: uniqueStrings(configPathList)})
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
	entry  *AssetLedgerEntry
	exists bool
	remove bool
	keep   bool
}

func seedPointsInto(entry *AssetLedgerEntry, target string) bool {
	if entry == nil || target == "" {
		return false
	}
	cleanTarget := filepath.Clean(target)
	prefix := cleanTarget + string(os.PathSeparator)
	matchesValue := func(s string) bool {
		if strings.TrimSpace(s) == "" {
			return false
		}
		vp := filepath.Clean(s)
		return vp == cleanTarget || strings.HasPrefix(vp, prefix)
	}
	for _, s := range entry.Seeded {
		if sv, ok := s.Value.(string); ok && matchesValue(sv) {
			return true
		}
	}
	return false
}

// AssetPurgeFilter limits a purge to explicit ids and/or a kind. Empty means
// all managed assets.
type AssetPurgeFilter struct {
	IDs  []string
	Kind string
}

func planAssetPurge(al *AssetLedger, engine string, force bool, filter AssetPurgeFilter) (*assetPurgePlan, error) {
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
		if seedPointsInto(e, e.Path) {
			msg := fmt.Sprintf("seeded runtime key still points into %s; runtime config was not changed", e.Path)
			plan.warnings = append(plan.warnings, msg)
			if !force {
				return nil, conflictf("%s; use --force to purge the asset without touching runtime config", msg)
			}
		}
		plan.items = append(plan.items, assetPurgeItem{entry: e, exists: st.Exists, remove: true})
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
	plan, err := planAssetPurge(al, engine, force, filter)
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
