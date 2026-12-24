package pluginmgr

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"voicego/internal/configedit"
	"voicego/internal/hostcompat"
)

func requirementProvidesCatalog(req Requirement) bool {
	for _, p := range req.ProvidedBy {
		if p == "catalog" {
			return true
		}
	}
	return false
}

// installedCatalogProviders builds preflight catalog providers from healthy
// installed ledger assets bound to catalog-provided requirements. Entries whose
// tree no longer matches the current binding root are not providers.
func (env *assetEnv) installedCatalogProviders() (map[string]PreflightCatalogProvider, error) {
	out := map[string]PreflightCatalogProvider{}
	if env == nil || env.assetLedger == nil || env.manifest == nil || env.manifest.Assets == nil {
		return out, nil
	}
	ids := make([]string, 0, len(env.assetLedger.Assets))
	for id := range env.assetLedger.Assets {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		entry := env.assetLedger.Assets[id]
		if entry == nil {
			continue
		}
		k, ok := env.manifest.Assets.Kinds[entry.Kind]
		if !ok {
			continue
		}
		req, ok := env.requirement(k.Binding.Requirement)
		if !ok || !requirementProvidesCatalog(req) {
			continue
		}
		st, err := inspectAssetDirState(entry.Path, env.assetLedger, env.engine, entry.InstallPath)
		if err != nil {
			return nil, err
		}
		if !(st.Managed && st.Valid && st.Exists && !st.Conflict) {
			continue
		}
		root, _, err := env.assetRoot(k)
		if err != nil {
			return nil, err
		}
		target, err := AssetInstallTarget(root, entry.InstallPath)
		if err != nil {
			return nil, err
		}
		if filepath.Clean(target) != filepath.Clean(entry.Path) {
			// The runtime binding root moved away from the installed tree;
			// it no longer provides this requirement until reinstalled.
			continue
		}
		p, exists := out[req.ID]
		if exists {
			if filepath.Clean(p.Root) != filepath.Clean(root) {
				return nil, validationf("catalog assets for requirement %q resolve to inconsistent binding roots %q and %q", req.ID, p.Root, root)
			}
			p.AssetIDs = append(p.AssetIDs, id)
			p.AssetIDs = uniqueStrings(p.AssetIDs)
			sort.Strings(p.AssetIDs)
			out[req.ID] = p
			continue
		}
		out[req.ID] = PreflightCatalogProvider{
			Requirement: req.ID, Root: root, AssetIDs: []string{id},
		}
	}
	return out, nil
}

// selectedCatalogProviders merges planned/selected assets with installed
// providers. Selected assets whose tree is not committed yet are marked
// Planned when no healthy installed provider exists for the requirement.
func (env *assetEnv) selectedCatalogProviders(base map[string]PreflightCatalogProvider, actions []*assetAction, exclude map[string]bool) (map[string]PreflightCatalogProvider, error) {
	out := make(map[string]PreflightCatalogProvider, len(base))
	for k, v := range base {
		out[k] = v
	}
	for _, a := range actions {
		if a == nil || a.action == "remove" {
			continue
		}
		if a.desc.ID == "" || exclude[a.desc.ID] {
			continue
		}
		if !a.hasDesc && a.kind.Binding.Requirement == "" {
			continue
		}
		k := a.kind
		if k.Binding.Requirement == "" && env.manifest != nil && env.manifest.Assets != nil {
			if mk, ok := env.manifest.Assets.Kinds[a.desc.Kind]; ok {
				k = mk
			}
		}
		req, ok := env.requirement(k.Binding.Requirement)
		if !ok || !requirementProvidesCatalog(req) {
			continue
		}
		root, _, err := env.assetRoot(k)
		if err != nil {
			return nil, err
		}
		if exists, ok := out[req.ID]; ok {
			if filepath.Clean(exists.Root) != filepath.Clean(root) {
				return nil, validationf("selected catalog assets for requirement %q resolve to inconsistent binding roots %q and %q", req.ID, exists.Root, root)
			}
			if a.action == "install" || a.action == "reinstall" || a.action == "update" {
				// A selected new/repaired tree is planned even if another
				// installed asset satisfies the same requirement.
				if !installedContributionExists(base, req.ID, a.desc.ID) {
					exists.Planned = true
				}
			}
			exists.AssetIDs = append(exists.AssetIDs, a.desc.ID)
			exists.AssetIDs = uniqueStrings(exists.AssetIDs)
			sort.Strings(exists.AssetIDs)
			out[req.ID] = exists
			continue
		}
		out[req.ID] = PreflightCatalogProvider{
			Requirement: req.ID, Root: root, AssetIDs: []string{a.desc.ID}, Planned: true,
		}
	}
	for reqID, p := range out {
		// If a healthy installed provider remains, the requirement root is
		// already present and explicit config matches it; keep Planned false.
		if baseProv, ok := base[reqID]; ok && len(baseProv.AssetIDs) > 0 && len(p.AssetIDs) > 0 {
			if !allExcluded(baseProv.AssetIDs, exclude) {
				p.Planned = false
			}
		}
		if len(p.AssetIDs) == 0 {
			delete(out, reqID)
			continue
		}
		p.AssetIDs = uniqueStrings(p.AssetIDs)
		sort.Strings(p.AssetIDs)
		out[reqID] = p
	}
	return out, nil
}

func installedContributionExists(base map[string]PreflightCatalogProvider, reqID, assetID string) bool {
	p, ok := base[reqID]
	if !ok {
		return false
	}
	for _, id := range p.AssetIDs {
		if id == assetID {
			return true
		}
	}
	return false
}

func allExcluded(ids []string, exclude map[string]bool) bool {
	for _, id := range ids {
		if !exclude[id] {
			return false
		}
	}
	return true
}

// freshInstallAssetStage holds the private staged catalog trees and the
// derived temp config used for fresh plugin install preflight/conformance.
type freshInstallAssetStage struct {
	Providers     map[string]PreflightCatalogProvider
	OverlayConfig []byte
	cleanup       func()
}

func (s *freshInstallAssetStage) Cleanup() {
	if s != nil && s.cleanup != nil {
		s.cleanup()
	}
}

// prepareFreshInstallAssets stages selected catalog assets into a private temp
// root, builds catalog providers and a temp conformance config overlay, and
// validates binding conflicts before any plugin/config/journal mutation.
func prepareFreshInstallAssets(ctx context.Context, m *Manager, engine string, manifest *Manifest, pluginVersion string, template, configData []byte, req AssetInstallRequest) (*freshInstallAssetStage, error) {
	env, err := buildAssetEnv(ctx, m, engine, manifest, pluginVersion, template, req.Offline, req.AllowUnsigned)
	if err != nil {
		return nil, err
	}
	// Preflight/conformance use the effective config the plugin will see;
	// buildAssetEnv reads the same on-disk config (or template).
	selected, err := selectionForInstall(env, req, false)
	if err != nil {
		return nil, err
	}
	if len(selected) == 0 {
		return &freshInstallAssetStage{OverlayConfig: configData}, nil
	}
	actions := make([]*assetAction, 0, len(selected))
	for _, desc := range selected {
		a, aerr := env.planInstallAction(desc, req, false)
		if aerr != nil {
			return nil, aerr
		}
		actions = append(actions, a)
	}
	if _, err := checkAssetSelection(env, actions); err != nil {
		return nil, err
	}
	for _, a := range actions {
		if a == nil || a.action == "remove" || a.action == "none" {
			continue
		}
		if err := env.bindingConfigConflict(a.kind); err != nil {
			return nil, err
		}
	}
	tempBase, err := os.MkdirTemp("", "voicego-install-asset-stage-")
	if err != nil {
		return nil, wrapErr(configedit.ExitOperational, "install", err, "create private asset staging root")
	}
	if err := os.Chmod(tempBase, 0o700); err != nil {
		_ = removeTreeSafely(tempBase)
		return nil, wrapErr(configedit.ExitOperational, "install", err, "chmod private asset staging root")
	}
	cleanup := func() { _ = removeTreeSafely(tempBase) }
	fail := func(cause error) (*freshInstallAssetStage, error) {
		cleanup()
		return nil, cause
	}
	rootGroups := map[string]string{}
	nextGroup := 0
	groupFor := func(finalRoot string) (string, error) {
		key := filepath.Clean(finalRoot)
		if staged, ok := rootGroups[key]; ok {
			return staged, nil
		}
		nextGroup++
		staged := filepath.Join(tempBase, fmt.Sprintf("root-%d", nextGroup))
		if err := os.MkdirAll(staged, 0o700); err != nil {
			return "", wrapErr(configedit.ExitOperational, "install", err, "create staged asset root")
		}
		rootGroups[key] = staged
		return staged, nil
	}
	providers := map[string]PreflightCatalogProvider{}
	for _, a := range actions {
		if a == nil || a.action == "remove" || a.action == "none" {
			continue
		}
		if unmet := hostcompatUnmet(env, a); len(unmet) > 0 {
			return fail(validationf("asset %s artifact %s is not compatible with host %s: %s", a.desc.ID, a.artifact.Variant, env.host.Describe(), strings.Join(unmet, ", ")))
		}
		stagedRoot, gerr := groupFor(a.root)
		if gerr != nil {
			return fail(gerr)
		}
		stagedTarget, terr := AssetInstallTarget(stagedRoot, a.desc.InstallPath)
		if terr != nil {
			return fail(terr)
		}
		opts := m.downloadOptions()
		opts.Offline = req.Offline || m.Offline
		opts.Label = a.desc.ID
		archive, _, derr := DownloadAsset(ctx, catalogAssetFromArtifact(a.artifact), opts)
		if derr != nil {
			return fail(derr)
		}
		if mkErr := os.MkdirAll(filepath.Dir(stagedTarget), 0o700); mkErr != nil {
			return fail(wrapErr(configedit.ExitOperational, "install", mkErr, "create staged asset parent %s", filepath.Dir(stagedTarget)))
		}
		ext, eerr := ExtractAssetArchiveWithLayout(archive, a.artifact.Format, tempBase, a.layout)
		if eerr != nil {
			return fail(eerr)
		}
		if err := os.Rename(ext.Dir, stagedTarget); err != nil {
			_ = os.RemoveAll(ext.Dir)
			return fail(wrapErr(configedit.ExitOperational, "install", err, "place staged asset tree for %s", a.desc.ID))
		}
		if unmet := hostcompatUnmet(env, a); len(unmet) > 0 {
			return fail(validationf("staged asset %s artifact %s is not compatible with host %s: %s", a.desc.ID, a.artifact.Variant, env.host.Describe(), strings.Join(unmet, ", ")))
		}
		kind := a.kind
		req, ok := env.requirement(kind.Binding.Requirement)
		if !ok || !requirementProvidesCatalog(req) {
			continue
		}
		p, exists := providers[req.ID]
		if exists {
			if filepath.Clean(p.Root) != filepath.Clean(stagedRoot) {
				return fail(validationf("selected catalog assets for requirement %q resolve to inconsistent binding roots %q and %q", req.ID, p.Root, stagedRoot))
			}
			p.AssetIDs = append(p.AssetIDs, a.desc.ID)
		} else {
			p = PreflightCatalogProvider{
				Requirement: req.ID, Root: stagedRoot, AssetIDs: []string{a.desc.ID}, Staged: true,
			}
		}
		p.AssetIDs = uniqueStrings(p.AssetIDs)
		sort.Strings(p.AssetIDs)
		providers[req.ID] = p
	}
	overlay := map[string]any{}
	seenSeedKey := map[string]bool{}
	for _, a := range actions {
		if a == nil || a.action == "remove" || a.action == "none" {
			continue
		}
		for _, ev := range env.evaluateSeeds(a.desc, a.kind, a.options, true) {
			if ev.skipped {
				continue
			}
			key := ev.view.RuntimeKey
			if key == "" || seenSeedKey[key] {
				continue
			}
			seenSeedKey[key] = true
			val := ev.value
			if strings.HasPrefix(ev.tag, "binding:") {
				kind := a.kind
				if p, ok := providers[kind.Binding.Requirement]; ok {
					val = p.Root
				}
			}
			overlay[key] = val
		}
	}
	// Map binding runtime keys to the staged root for temp conformance. An
	// explicit config value already validated against the final binding root
	// is overridden only in the temp copy; the persistent config is untouched.
	for reqID, p := range providers {
		req, ok := env.requirement(reqID)
		if !ok || req.ConfigKey == "" {
			continue
		}
		overlay[req.ConfigKey] = p.Root
	}
	overlayConfig, oerr := applyConfigOverlay(configData, overlay)
	if oerr != nil {
		return fail(oerr)
	}
	return &freshInstallAssetStage{Providers: providers, OverlayConfig: overlayConfig, cleanup: cleanup}, nil
}

func hostcompatUnmet(env *assetEnv, a *assetAction) []string {
	if env == nil || a == nil {
		return nil
	}
	return hostcompatUnmetConstraints(env, a.artifact.HostRequirements)
}

// requirementFallbackUsable reports whether a requirement has a usable
// system/user (or compiled system default) fallback independent of catalog
// assets. It is used by remove guards when the last catalog provider goes
// away.
func (env *assetEnv) requirementFallbackUsable(req Requirement, kind ManifestAssetKind) bool {
	provided := map[string]bool{}
	for _, p := range req.ProvidedBy {
		provided[p] = true
	}
	if !provided["system"] && !provided["user"] {
		return false
	}
	usable := func(path string) bool {
		path = strings.TrimSpace(path)
		if path == "" {
			return false
		}
		fi, err := os.Stat(path)
		if err != nil {
			return false
		}
		switch req.Kind {
		case "model_dir":
			if !fi.IsDir() {
				return false
			}
			entries, rerr := os.ReadDir(path)
			return rerr == nil && len(entries) > 0
		case "library":
			return fi.Mode().IsRegular()
		default:
			return fi.IsDir()
		}
	}
	var explicit string
	if req.ConfigKey != "" {
		if raw, ok := lookupConfigValue(env.cfgDoc, req.ConfigKey); ok {
			if s, ok := raw.(string); ok && !configedit.SeedValueReplaceable(s) {
				explicit = expandUserPath(s, env.m.Getenv)
			}
		}
	}
	// Explicit config pointing at the catalog binding root is not an
	// independent user fallback; look at the requirement default instead.
	bindingRoot := ""
	if r, _, err := env.assetRoot(kind); err == nil {
		bindingRoot = filepath.Clean(r)
	}
	if provided["user"] && explicit != "" && filepath.Clean(explicit) != bindingRoot {
		if usable(explicit) {
			return true
		}
	}
	if req.Default != "" && usable(expandUserPath(req.Default, env.m.Getenv)) {
		return true
	}
	if provided["system"] && explicit == "" && req.Default == "" && req.BundledPath == "" &&
		(req.Kind == "voice_data" || req.Kind == "data_dir") {
		// Compiled-in system default (for example classic eSpeak's compiled
		// espeak-data path) cannot be stat-checked from an empty config.
		return true
	}
	_ = provided["user"]
	return false
}

func configValuesEqual(a, b any) bool {
	return canonicalRaw(json.RawMessage(mustMarshal(a))) == canonicalRaw(json.RawMessage(mustMarshal(b)))
}

func seedPathRelation(seed, target string) (equal, inside, ancestor bool) {
	s := filepath.Clean(seed)
	t := filepath.Clean(target)
	if s == t {
		return true, false, false
	}
	if strings.HasPrefix(s, t+string(os.PathSeparator)) {
		return false, true, false
	}
	if strings.HasPrefix(t, s+string(os.PathSeparator)) {
		return false, false, true
	}
	return false, false, false
}

func hostcompatUnmetConstraints(env *assetEnv, h hostcompat.HostRequirements) []string {
	return hostcompat.UnmetConstraints(env.host, h)
}

// installedCatalogProvidersFromState computes catalog providers from the
// installed asset ledger without requiring a catalog index. Manifest binding
// declarations and the effective config are enough to resolve binding roots
// and verify installed tree locations.
func installedCatalogProvidersFromState(m *Manager, engine string, manifest *Manifest, configData []byte) (map[string]PreflightCatalogProvider, error) {
	if m == nil || manifest == nil || manifest.Assets == nil {
		return map[string]PreflightCatalogProvider{}, nil
	}
	al, err := LoadAssetLedger(m.Paths, engine)
	if err != nil {
		return nil, err
	}
	if al == nil {
		return map[string]PreflightCatalogProvider{}, nil
	}
	env := &assetEnv{
		m: m, engine: engine, manifest: manifest,
		cfgDoc: decodeConfigMap(configData), assetLedger: al,
	}
	return env.installedCatalogProviders()
}

func filterCatalogProviders(base map[string]PreflightCatalogProvider, exclude map[string]bool) map[string]PreflightCatalogProvider {
	out := make(map[string]PreflightCatalogProvider, len(base))
	for reqID, p := range base {
		ids := p.AssetIDs[:0:0]
		for _, id := range p.AssetIDs {
			if !exclude[id] {
				ids = append(ids, id)
			}
		}
		if len(ids) == 0 {
			continue
		}
		p.AssetIDs = ids
		sort.Strings(p.AssetIDs)
		out[reqID] = p
	}
	return out
}

func sortedCatalogProviders(m map[string]PreflightCatalogProvider) []PreflightCatalogProvider {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]PreflightCatalogProvider, 0, len(keys))
	for _, k := range keys {
		p := m[k]
		p.AssetIDs = append([]string(nil), p.AssetIDs...)
		sort.Strings(p.AssetIDs)
		out = append(out, p)
	}
	return out
}
