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
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"voicego/internal/configedit"
	"voicego/internal/hostcompat"
	enginehost "voicego/internal/plugin"
)

// assetEnv holds the resolved install-time asset context for one engine.
// It is strictly read-only with respect to runtime config and plugin ledgers
// unless an operation explicitly commits a configedit seed transaction.
type assetEnv struct {
	m                 *Manager
	engine            string
	pluginDir         string
	manifest          *Manifest
	pluginVersion     string
	template          []byte
	rootState         *RootConfigState
	configPath        string
	cfgData           []byte
	cfgExists         bool
	cfgDoc            map[string]any
	catalog           *IndexResult
	pluginCatalog     *CatalogPlugin
	descriptors       []CatalogAssetDescriptor
	host              hostcompat.HostProfile
	assetLedger       *AssetLedger
	assetLedgerExists bool
	trust             AssetTrustProof
	// deferOptionValidation marks a dry-run preview where the bundle
	// manifest could not be obtained, so install option schemas and seeds
	// are unknown. The preview warns and defers validation instead of
	// failing on options that cannot be checked.
	deferOptionValidation bool
}

func (m *Manager) hostProfile() (hostcompat.HostProfile, error) {
	if m != nil && m.Host != nil {
		return *m.Host, nil
	}
	p, err := hostcompat.Probe()
	if err != nil {
		return hostcompat.HostProfile{}, validationf("host compatibility probe failed: %v", err)
	}
	if p == nil {
		return hostcompat.HostProfile{}, validationf("host compatibility probe returned no profile")
	}
	return *p, nil
}

func decodeConfigMap(data []byte) map[string]any {
	doc := map[string]any{}
	if len(bytes.TrimSpace(data)) == 0 {
		return doc
	}
	_, _ = toml.Decode(string(data), &doc)
	return doc
}

func readInstalledTemplate(versionDirPath string, mf *Manifest) ([]byte, error) {
	if mf == nil || mf.EngineDefaults == nil || strings.TrimSpace(mf.EngineDefaults.ConfigTemplate) == "" {
		return nil, nil
	}
	data, err := readContainedRegular(versionDirPath, mf.EngineDefaults.ConfigTemplate)
	if err != nil {
		return nil, err
	}
	return data, nil
}

// newAssetEnvStandalone loads the asset context for an installed plugin.
func newAssetEnvStandalone(ctx context.Context, m *Manager, engine string, offline, allowUnsigned bool) (*assetEnv, error) {
	engine = strings.TrimSpace(engine)
	if !validEngineName(engine) {
		return nil, validationf("invalid engine name %q", engine)
	}
	ledger, ok, err := LoadLedger(m.Paths, engine)
	if err != nil {
		return nil, err
	}
	if !ok || ledger == nil || ledger.Active == "" {
		return nil, validationf("plugin %q is not installed", engine)
	}
	activeDir := versionDir(m, engine, ledger.Active)
	manifestPath := filepath.Join(activeDir, enginehost.PluginManifestFilename)
	data, ferr := os.ReadFile(manifestPath)
	if ferr != nil {
		if IsCode(ferr, configedit.ExitOperational) || IsCode(ferr, configedit.ExitValidation) || IsCode(ferr, configedit.ExitConflict) || IsCode(ferr, configedit.ExitUsage) {
			return nil, ferr
		}
		return nil, wrapErr(configedit.ExitOperational, "asset", ferr, "read installed manifest %s", manifestPath)
	}
	manifest, err := ParseManifest(data)
	if err != nil {
		return nil, err
	}
	template, err := readInstalledTemplate(activeDir, manifest)
	if err != nil {
		return nil, wrapErr(configedit.ExitOperational, "asset", err, "read installed config template for %s", engine)
	}
	env, err := buildAssetEnv(ctx, m, engine, manifest, manifest.PluginVersion, template, offline, allowUnsigned)
	if err != nil {
		return nil, err
	}
	env.pluginDir = activeDir
	return env, nil
}

func buildAssetEnv(ctx context.Context, m *Manager, engine string, manifest *Manifest, pluginVersion string, template []byte, offline, allowUnsigned bool) (*assetEnv, error) {
	env := &assetEnv{m: m, engine: engine, manifest: manifest, pluginVersion: pluginVersion, template: template}

	var rootState *RootConfigState
	if readableFile(m.Root) {
		st, err := LoadRootState(ctx, m.Root)
		if err != nil {
			return nil, err
		}
		rootState = st
	}
	env.rootState = rootState
	env.configPath = configPathFor(m, rootState, engine)
	data, exists, err := readFileIfExists(env.configPath)
	if err != nil {
		return nil, err
	}
	env.cfgExists = exists
	env.cfgData = data
	if !exists {
		env.cfgData = template
	}
	env.cfgDoc = decodeConfigMap(env.cfgData)

	idx, err := m.loadCatalogWithOfflineAllow(ctx, offline || m.Offline, allowUnsigned)
	if err != nil {
		return nil, err
	}
	env.catalog = idx
	if idx != nil {
		env.trust = idx.AssetTrust()
		if idx.Catalog != nil {
			if key, p, ok := findCatalogPluginLoose(idx.Catalog, engine); ok {
				_ = key
				env.pluginCatalog = p
			}
		}
	}
	if env.pluginCatalog != nil {
		env.descriptors = env.pluginCatalog.Assets
	}
	if err := ValidatePluginAssetsAgainstManifest(env.descriptors, manifest, "engine "+engine, m.Version); err != nil {
		return nil, err
	}
	env.descriptors = applicableAssetDescriptors(env.descriptors, manifest, m.Version)
	host, err := m.hostProfile()
	if err != nil {
		return nil, err
	}
	env.host = host
	if _, statErr := os.Stat(AssetLedgerPath(m.Paths, engine)); statErr == nil {
		env.assetLedgerExists = true
	}
	al, err := LoadAssetLedger(m.Paths, engine)
	if err != nil {
		return nil, err
	}
	if al == nil {
		al = cloneAssetLedger(nil, engine)
	}
	env.assetLedger = al
	return env, nil
}

func (env *assetEnv) descriptor(id string) (CatalogAssetDescriptor, bool) {
	for _, d := range env.descriptors {
		if d.ID == id {
			return d, true
		}
	}
	return CatalogAssetDescriptor{}, false
}

func (env *assetEnv) kind(desc CatalogAssetDescriptor) (ManifestAssetKind, error) {
	if env.manifest == nil || env.manifest.Assets == nil {
		return ManifestAssetKind{}, validationf("engine %s has no asset kinds", env.engine)
	}
	k, ok := env.manifest.Assets.Kinds[desc.Kind]
	if !ok {
		return ManifestAssetKind{}, validationf("engine %s has no asset kind %q", env.engine, desc.Kind)
	}
	return k, nil
}

func (env *assetEnv) requirement(id string) (Requirement, bool) {
	if env.manifest == nil || env.manifest.Runtime == nil {
		return Requirement{}, false
	}
	for _, r := range env.manifest.Runtime.Requirements {
		if r.ID == id {
			return r, true
		}
	}
	return Requirement{}, false
}

// assetRoot resolves the binding root for a kind.
func (env *assetEnv) assetRoot(k ManifestAssetKind) (root, source string, err error) {
	switch k.Binding.Root {
	case BindingRootData:
		root = env.m.Paths.EngineDataDir(env.engine)
		return root, "engine_data", nil
	case BindingRootReqs:
		req, ok := env.requirement(k.Binding.Requirement)
		if !ok {
			return "", "", validationf("engine %s: binding requirement %q is not declared", env.engine, k.Binding.Requirement)
		}
		root = requirementConfigPath(req, env.cfgDoc, env.m.Getenv)
		if strings.TrimSpace(root) == "" {
			// Fall back to the requirement default when config parsing failed.
			if req.Default != "" {
				root = expandUserPath(req.Default, env.m.Getenv)
			} else if req.BundledPath != "" {
				root = filepath.FromSlash(req.BundledPath)
			}
		}
		if strings.TrimSpace(root) == "" {
			return "", "", validationf("engine %s: cannot resolve root for requirement %q", env.engine, k.Binding.Requirement)
		}
		return filepath.Clean(root), "requirement:" + req.ID, nil
	default:
		return "", "", validationf("engine %s: unsupported binding root %q", env.engine, k.Binding.Root)
	}
}

func (env *assetEnv) bindingNeedsSeed(k ManifestAssetKind) (Requirement, bool) {
	if k.Binding.Root != BindingRootReqs && k.Binding.Root != BindingRootData {
		return Requirement{}, false
	}
	if env.manifest == nil || env.manifest.Runtime == nil {
		return Requirement{}, false
	}
	req, ok := env.requirement(k.Binding.Requirement)
	if !ok {
		return Requirement{}, false
	}
	for _, p := range req.ProvidedBy {
		if p == "catalog" {
			return req, true
		}
	}
	return Requirement{}, false
}

// bindingConfigConflict reports an explicit runtime config value for a
// catalog-bound runtime key that points somewhere other than the binding root.
// Catalog assets never override explicit user configuration; the caller turns
// this into a validation error before any write or staging.
func (env *assetEnv) bindingConfigConflict(k ManifestAssetKind) error {
	if env.configKeyPresent(k.Binding.RuntimeKey) {
		v, ok := lookupConfigValue(env.cfgDoc, k.Binding.RuntimeKey)
		if !ok {
			return nil
		}
		raw, ok := v.(string)
		if !ok || configedit.SeedValueReplaceable(raw) {
			return nil
		}
		root, _, err := env.assetRoot(k)
		if err != nil {
			return err
		}
		expanded := filepath.Clean(expandUserPath(raw, env.m.Getenv))
		if expanded != filepath.Clean(root) {
			return validationf("binding conflict for runtime key %q: config value %q does not match binding root %q", k.Binding.RuntimeKey, raw, root)
		}
	}
	return nil
}

func (env *assetEnv) configKeyPresent(key string) bool {
	if len(env.cfgDoc) == 0 {
		return false
	}
	_, ok := lookupConfigValue(env.cfgDoc, key)
	return ok
}

// configKeyBlocksSeed reports whether an existing config value is meaningful
// enough that a one-time seed must not replace it. Absent, blank, and
// placeholder values are seedable.
func (env *assetEnv) configKeyBlocksSeed(key string) bool {
	if !env.configKeyPresent(key) {
		return false
	}
	raw, ok := lookupConfigValue(env.cfgDoc, key)
	if !ok {
		return false
	}
	return !configedit.SeedValueReplaceable(raw)
}

// bindingSeedCanReplace reports whether a blank or placeholder value for a
// catalog-bound runtime key may be replaced by the binding-root seed. Data and
// voice-data keys treat empty and placeholder values as unset, so a catalog
// root fills them. model_dir keys can use empty as an engine auto-detection
// sentinel (for example piper's models_path=""), so they are seeded only when
// the key is absent; an existing value is never replaced.
func bindingSeedCanReplace(req Requirement) bool {
	switch req.Kind {
	case "data", "data_dir", "voice_data":
		return true
	default:
		return false
	}
}

// bindingSeedBlocksKey reports whether an existing value for a catalog-bound
// runtime key must keep its value instead of receiving the binding-root seed.
func (env *assetEnv) bindingSeedBlocksKey(req Requirement, key string) bool {
	if !env.configKeyPresent(key) {
		return false
	}
	raw, ok := lookupConfigValue(env.cfgDoc, key)
	if !ok {
		return false
	}
	if !configedit.SeedValueReplaceable(raw) {
		return true
	}
	return !bindingSeedCanReplace(req)
}

// unresolvedUserPath reports whether expandUserPath left a leading tilde in a
// path because HOME was unavailable. Such a value must never be persisted as a
// runtime config seed: consumers do not expand it.
func unresolvedUserPath(p string) bool {
	p = strings.TrimSpace(p)
	return p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`)
}

// resolveInstallOptions merges schema defaults with explicit CLI selections,
// validates types/enums/bounds, and normalizes numbers for stable ledger JSON.
func resolveInstallOptions(kind ManifestAssetKind, desc CatalogAssetDescriptor, provided map[string]string) (map[string]any, error) {
	out := map[string]any{}
	var props map[string]ManifestOptionProperty
	var required []string
	additional := false
	if kind.InstallOptions != nil {
		props = kind.InstallOptions.Properties
		required = kind.InstallOptions.Required
		if kind.InstallOptions.AdditionalProperties != nil {
			additional = *kind.InstallOptions.AdditionalProperties
		}
	}
	for name, raw := range provided {
		prop, ok := props[name]
		if !ok {
			if !additional {
				return nil, validationf("unknown install option %q for asset kind %q", name, desc.Kind)
			}
			out[name] = raw
			continue
		}
		v, err := parseOptionString(raw, prop, "install option "+name)
		if err != nil {
			return nil, err
		}
		out[name] = v
	}
	for name, prop := range props {
		if _, ok := out[name]; ok {
			continue
		}
		if len(prop.Default) > 0 && string(prop.Default) != "null" {
			var v any
			if err := decodeRawStrict(prop.Default, &v); err != nil {
				return nil, validationf("install option %s default is invalid", name)
			}
			if err := validateOptionValue(v, prop, "install option "+name); err != nil {
				return nil, err
			}
			out[name] = normalizeOptionValue(v)
		}
	}
	for _, name := range required {
		if _, ok := out[name]; !ok {
			return nil, validationf("install option %q is required", name)
		}
	}
	for name, prop := range props {
		v, ok := out[name]
		if !ok {
			continue
		}
		if err := validateOptionValue(optionValueForCheck(v), prop, "install option "+name); err != nil {
			return nil, err
		}
		if prop.EnumSource == "artifacts.variant" {
			s, ok := v.(string)
			if !ok {
				return nil, validationf("install option %s must select an artifact variant", name)
			}
			found := false
			for _, a := range desc.Artifacts {
				if a.Variant == s {
					found = true
					break
				}
			}
			if !found {
				return nil, validationf("install option %s=%q does not match any artifact variant for %s", name, s, desc.ID)
			}
		}
	}
	return out, nil
}

func normalizeOptionValue(v any) any {
	switch x := v.(type) {
	case json.Number:
		if !strings.ContainsAny(string(x), ".eE") {
			if n, err := strconv.ParseInt(string(x), 10, 64); err == nil {
				return n
			}
		}
		if f, err := strconv.ParseFloat(string(x), 64); err == nil {
			return f
		}
		return x
	default:
		return v
	}
}

func optionValueForCheck(v any) any {
	switch x := v.(type) {
	case int64:
		return json.Number(strconv.FormatInt(x, 10))
	case int:
		return json.Number(strconv.Itoa(x))
	case float64:
		return json.Number(strconv.FormatFloat(x, 'g', -1, 64))
	case json.Number:
		return x
	default:
		return v
	}
}

func parseOptionString(raw string, prop ManifestOptionProperty, label string) (any, error) {
	var v any
	switch prop.Type {
	case "string":
		v = raw
	case "bool":
		switch raw {
		case "true":
			v = true
		case "false":
			v = false
		default:
			return nil, validationf("%s must be true or false", label)
		}
	case "int":
		if raw == "" || strings.ContainsAny(raw, ".eE") {
			return nil, validationf("%s must be an integer", label)
		}
		if _, err := strconv.ParseInt(raw, 10, 64); err != nil {
			return nil, validationf("%s must be an integer", label)
		}
		v = json.Number(raw)
	case "number":
		if raw == "" {
			return nil, validationf("%s must be a number", label)
		}
		if _, err := strconv.ParseFloat(raw, 64); err != nil {
			return nil, validationf("%s must be a number", label)
		}
		v = json.Number(raw)
	default:
		return nil, validationf("%s has unsupported option type", label)
	}
	if err := validateOptionValue(v, prop, label); err != nil {
		return nil, err
	}
	return normalizeOptionValue(v), nil
}

func optionStringValue(opts map[string]any, key string) string {
	if v, ok := opts[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

func assetVariantPriority(variant string) int {
	switch variant {
	case "bundled":
		return 0
	case "distro":
		return 1
	case "native":
		return 2
	default:
		return 3
	}
}

func sortCatalogArtifacts(artifacts []CatalogArtifact) []CatalogArtifact {
	out := append([]CatalogArtifact(nil), artifacts...)
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if pa, pb := assetVariantPriority(a.Variant), assetVariantPriority(b.Variant); pa != pb {
			return pa < pb
		}
		if a.Variant != b.Variant {
			return a.Variant < b.Variant
		}
		if a.OS != b.OS {
			return a.OS < b.OS
		}
		if a.Arch != b.Arch {
			return a.Arch < b.Arch
		}
		return a.URL < b.URL
	})
	return out
}

func (env *assetEnv) selectArtifact(desc CatalogAssetDescriptor, opts map[string]any) (CatalogArtifact, *hostcompat.Selection, *CatalogArtifact, error) {
	if len(desc.Artifacts) == 0 {
		return CatalogArtifact{}, nil, nil, validationf("asset %s has no artifacts", desc.ID)
	}
	ordered := sortCatalogArtifacts(desc.Artifacts)
	candidates := make([]hostcompat.ArtifactCandidate, 0, len(ordered))
	for i, a := range ordered {
		candidates = append(candidates, hostcompat.ArtifactCandidate{
			Variant: a.Variant, HostRequirements: a.HostRequirements, Order: i + 1,
		})
	}
	if want := optionStringValue(opts, "variant"); want != "" {
		for i := range ordered {
			if ordered[i].Variant != want {
				continue
			}
			if verr := hostcompat.ValidateHostRequirements(ordered[i].HostRequirements); verr != nil {
				return CatalogArtifact{}, nil, nil, validationf("asset %s artifact %s invalid host_requirements: %v", desc.ID, ordered[i].Variant, verr)
			}
			sel := &hostcompat.Selection{Host: env.host}
			if unmet := hostcompat.UnmetConstraints(env.host, ordered[i].HostRequirements); len(unmet) > 0 {
				for j, a := range ordered {
					var u []string
					if a.Variant == want {
						u = unmet
					} else {
						u = []string{"not selected (variant override " + want + ")"}
					}
					sel.Rejected = append(sel.Rejected, hostcompat.Rejection{Variant: a.Variant, Order: j + 1, Unmet: u})
				}
				sel.Rejected = append([]hostcompat.Rejection(nil), sel.Rejected...)
				return CatalogArtifact{}, sel, nil, &hostcompat.SelectionError{AssetID: desc.ID, Host: env.host, Rejected: sel.Rejected}
			}
			c := candidates[i]
			sel.Chosen = &c
			sel.ChosenID = want
			for j, a := range ordered {
				if a.Variant == want {
					sel.Rejected = append(sel.Rejected, hostcompat.Rejection{Variant: a.Variant, Order: j + 1, Selected: true})
				} else {
					sel.Rejected = append(sel.Rejected, hostcompat.Rejection{
						Variant: a.Variant, Order: j + 1,
						Unmet: []string{"not selected (variant override " + want + ")"},
					})
				}
			}
			sel.Rejected = append([]hostcompat.Rejection(nil), sel.Rejected...)
			chosen := ordered[i]
			return chosen, sel, &chosen, nil
		}
		return CatalogArtifact{}, nil, nil, validationf("asset %s has no artifact variant %q", desc.ID, want)
	}
	sel, err := hostcompat.SelectArtifact(desc.ID, env.host, candidates)
	if err != nil {
		var se *hostcompat.SelectionError
		if errors.As(err, &se) {
			if sel != nil {
				se.Rejected = append([]hostcompat.Rejection(nil), sel.Rejected...)
			}
			return CatalogArtifact{}, sel, nil, se
		}
		return CatalogArtifact{}, sel, nil, validationf("select artifact for %s: %v", desc.ID, err)
	}
	if sel == nil || sel.Chosen == nil {
		return CatalogArtifact{}, sel, nil, validationf("select artifact for %s: no compatible artifact", desc.ID)
	}
	chosen := ordered[sel.Chosen.Order-1]
	return chosen, sel, &chosen, nil
}

func (env *assetEnv) effectiveLayout(desc CatalogAssetDescriptor, k ManifestAssetKind, art CatalogArtifact) (assetLayoutSpec, error) {
	spec := assetLayoutSpec{
		Validator:   k.Layout.Validator,
		Kind:        desc.Kind,
		InstallPath: desc.InstallPath,
		Required:    append([]string(nil), k.Layout.Required...),
		Forbidden:   append([]string(nil), k.Layout.Forbidden...),
	}
	if len(art.Layout) > 0 && string(art.Layout) != "null" {
		pin, err := parseCatalogLayoutPin(art.Layout)
		if err != nil {
			return assetLayoutSpec{}, validationf("asset %s artifact layout: %v", desc.ID, err)
		}
		if err := validateLayoutPinRefinement(*pin, k.Layout, "asset "+desc.ID, 0); err != nil {
			return assetLayoutSpec{}, validationf("%v", err)
		}
		// A pin may add required patterns but never relax manifest-signed
		// constraints; forbidden patterns must match the manifest.
		if len(pin.Required) > 0 {
			spec.Required = append([]string(nil), pin.Required...)
		}
	}
	return spec, nil
}

func assetFieldValue(desc CatalogAssetDescriptor, field string) (any, bool) {
	switch field {
	case "id":
		return desc.ID, desc.ID != ""
	case "kind":
		return desc.Kind, desc.Kind != ""
	case "asset_version":
		return desc.AssetVersion, desc.AssetVersion != ""
	case "display_name":
		return desc.DisplayName, desc.DisplayName != ""
	case "description":
		return desc.Description, desc.Description != ""
	case "language":
		return desc.Language, desc.Language != ""
	case "voice":
		return desc.Voice, desc.Voice != ""
	case "license":
		return desc.License, desc.License != ""
	case "license_url":
		return desc.LicenseURL, desc.LicenseURL != ""
	case "license_class":
		return desc.LicenseClass, desc.LicenseClass != ""
	case "source_url":
		return desc.SourceURL, desc.SourceURL != ""
	case "source_revision":
		return desc.SourceRevision, desc.SourceRevision != ""
	case "build_recipe":
		return desc.BuildRecipe, desc.BuildRecipe != ""
	case "install_path":
		return desc.InstallPath, desc.InstallPath != ""
	default:
		return nil, false
	}
}

type assetSeedEval struct {
	view    AssetSeedView
	tag     string
	value   any
	skipped bool
	reason  string
}

func assetSeedTag(assetID, runtimeKey string) string {
	if assetID == "" {
		return "binding:" + runtimeKey
	}
	return "asset:" + assetID + ":" + runtimeKey
}

// evaluateSeeds evaluates manifest seed rules for one asset and option set.
// seedRuleValue resolves one manifest seed rule against descriptor metadata and
// install options, without consulting the runtime config.
func seedRuleValue(rule ManifestAssetSeed, desc CatalogAssetDescriptor, opts map[string]any) (any, bool, string) {
	if rule.OnlyIfOption != "" {
		optVal, present := opts[rule.OnlyIfOption]
		if !present {
			return nil, false, "condition_not_met"
		}
		if len(rule.OnlyIfValue) > 0 {
			canon := canonicalRaw(mustMarshal(optionValueForCheck(optVal)))
			if canon != canonicalRaw(rule.OnlyIfValue) {
				return nil, false, "condition_not_met"
			}
		} else {
			if b, isBool := optVal.(bool); !isBool || !b {
				return nil, false, "condition_not_met"
			}
		}
	}
	vf := rule.ValueFrom
	switch {
	case strings.HasPrefix(vf, "asset."):
		val, avail := assetFieldValue(desc, strings.TrimPrefix(vf, "asset."))
		if !avail {
			return nil, false, "value_unavailable"
		}
		return val, true, ""
	case strings.HasPrefix(vf, "install_option."):
		opt := strings.TrimPrefix(vf, "install_option.")
		val, present := opts[opt]
		if !present {
			return nil, false, "option_absent"
		}
		return val, true, ""
	case strings.HasPrefix(vf, "literal:"):
		return strings.TrimPrefix(vf, "literal:"), true, ""
	case strings.HasPrefix(vf, "literal."):
		return strings.TrimPrefix(vf, "literal."), true, ""
	default:
		return nil, false, "unsupported_value_source"
	}
}

func (env *assetEnv) evaluateSeeds(desc CatalogAssetDescriptor, k ManifestAssetKind, opts map[string]any, includeBinding bool) []assetSeedEval {
	var out []assetSeedEval
	for _, rule := range k.Seeds {
		ev := assetSeedEval{tag: assetSeedTag(desc.ID, rule.RuntimeKey), view: AssetSeedView{RuntimeKey: rule.RuntimeKey}}
		val, ok, reason := seedRuleValue(rule, desc, opts)
		if !ok {
			ev.skipped = true
			ev.reason = reason
			ev.view.Reason = reason
		} else {
			ev.value = val
			ev.view.Value = val
			if env.configKeyBlocksSeed(rule.RuntimeKey) {
				ev.skipped = true
				ev.reason = "key_present"
				ev.view.Reason = "key_present"
			}
		}
		// Apply binding-root seed separately so manifest seed tags stay stable.
		out = append(out, ev)
	}
	if includeBinding {
		if req, ok := env.bindingNeedsSeed(k); ok {
			root, _, rerr := env.assetRoot(k)
			if rerr == nil {
				ev := assetSeedEval{
					tag:   assetSeedTag("", k.Binding.RuntimeKey),
					view:  AssetSeedView{RuntimeKey: k.Binding.RuntimeKey, Value: root},
					value: root,
				}
				switch {
				case unresolvedUserPath(root):
					ev.skipped = true
					ev.reason = "path_unresolved"
					ev.view.Reason = "path_unresolved"
				case env.bindingSeedBlocksKey(req, k.Binding.RuntimeKey):
					ev.skipped = true
					ev.reason = "key_present"
					ev.view.Reason = "key_present"
				}
				out = append(out, ev)
			}
		}
	}
	return out
}

func splitSeedViews(evals []assetSeedEval) (pending []AssetSeedView, skipped []AssetSeedView) {
	for _, ev := range evals {
		if ev.skipped {
			skipped = append(skipped, ev.view)
		} else {
			pending = append(pending, ev.view)
		}
	}
	return pending, skipped
}

func artifactView(a CatalogArtifact) *AssetArtifactView {
	return &AssetArtifactView{
		Variant: a.Variant, OS: a.OS, Arch: a.Arch, URL: a.URL,
		SHA256: a.SHA256, Size: a.Size, Format: a.Format,
		HostRequirements: cloneHostRequirements(&a.HostRequirements),
	}
}

func cacheStateFor(m *Manager, a CatalogArtifact) (state string, cached bool, err error) {
	_ = catalogAssetFromArtifact(a)
	dir := m.Paths.DownloadsDir()
	p := filepath.Join(dir, strings.ToLower(a.SHA256))
	ok, verr := verifyCachedDownload(p, a.SHA256, a.Size)
	if verr != nil {
		return "", false, nil
	}
	if ok {
		return AssetStateCached, true, nil
	}
	return AssetStateAvailable, false, nil
}

func catalogAssetFromArtifact(a CatalogArtifact) CatalogAsset {
	return CatalogAsset{
		Variant: a.Variant, OS: a.OS, Arch: a.Arch, URL: a.URL,
		SHA256: a.SHA256, Size: a.Size, Format: a.Format,
		HostRequirements: cloneHostRequirements(&a.HostRequirements),
	}
}

// assetViewForDescriptor builds a list/info view without side effects.
func (env *assetEnv) assetViewForDescriptor(desc CatalogAssetDescriptor) AssetView {
	v := baseDescriptorView(desc)
	opts := map[string]any{}
	var entry *AssetLedgerEntry
	if env.assetLedger != nil {
		entry = env.assetLedger.Assets[desc.ID]
		if entry != nil && len(entry.InstallOptions) > 0 {
			opts = cloneAnyMap(entry.InstallOptions)
			if opts == nil {
				opts = map[string]any{}
			}
		}
	}
	k, kerr := env.kind(desc)
	if kerr == nil && len(opts) == 0 {
		if resolved, oerr := resolveInstallOptions(k, desc, nil); oerr == nil {
			opts = resolved
		}
	}
	var st assetDirState
	if kerr != nil {
		v.State = AssetStateConflict
		v.Message = kerr.Error()
	} else {
		v.BindingRoot = k.Binding.Root
		v.RuntimeKey = k.Binding.RuntimeKey
		if root, _, rerr := env.assetRoot(k); rerr != nil {
			v.State = AssetStateConflict
			v.Message = rerr.Error()
		} else if target, terr := AssetInstallTarget(root, desc.InstallPath); terr != nil {
			v.State = AssetStateConflict
			v.Message = terr.Error()
		} else {
			v.Destination = target
			var ierr error
			st, ierr = inspectAssetDirState(target, env.assetLedger, env.engine, desc.InstallPath)
			if ierr != nil {
				v.State = AssetStateConflict
				v.Message = ierr.Error()
			} else {
				v.State = assetDirStateStatus(st)
			}
		}
	}
	art, compatible, aerr := applyDescriptorCompatibility(env, &v, desc, opts)
	if compatible {
		applyCacheState(env.m, &v, art)
	} else if aerr != nil && v.Message == "" {
		v.Message = aerr.Error()
	}
	if entry != nil {
		v.Installed = st.Managed
		if st.Exists && st.Valid {
			v.State = AssetStateInstalled
		}
		if entry.AssetVersion != "" {
			v.AssetVersion = entry.AssetVersion
		}
		v.Path = entry.Path
		if !compatible {
			v.Size = entry.Artifact.Size
			v.Variant = entry.Artifact.Variant
			if entry.Artifact.Format != "" {
				v.Format = entry.Artifact.Format
			}
		}
	}
	if v.Installed {
		if st.Valid {
			v.State = AssetStateInstalled
		} else if st.Conflict {
			v.State = AssetStateConflict
		} else if st.Modified {
			v.State = AssetStateModified
		} else if !st.Exists {
			v.State = AssetStateMissing
		}
	} else if !compatible && v.State != AssetStateConflict {
		v.State = AssetStateConflict
	}
	if compatible && !v.Installed {
		if v.State == "" || v.State == AssetStateAvailable {
			if v.Cached {
				v.State = AssetStateCached
			} else {
				v.State = AssetStateAvailable
			}
		}
	}
	v.InstallOptions = opts
	if kerr == nil {
		seeds := env.evaluateSeeds(desc, k, opts, false)
		pending, skipped := splitSeedViews(seeds)
		v.Seeds = pending
		v.SeedsSkipped = skipped
	}
	if st.Reason != "" && (st.Modified || st.Conflict) {
		v.Warnings = append(v.Warnings, st.Reason)
	}
	return v
}

func sortDescriptors(descs []CatalogAssetDescriptor) []CatalogAssetDescriptor {
	out := append([]CatalogAssetDescriptor(nil), descs...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func descriptorParseID(raw string) (id, version string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", validationf("asset id is empty")
	}
	if i := strings.Index(raw, "@"); i >= 0 {
		id = raw[:i]
		version = raw[i+1:]
		if validAssetComponent(id) == false || version == "" {
			return "", "", validationf("invalid asset reference %q", raw)
		}
		return id, version, nil
	}
	if !validAssetComponent(raw) {
		return "", "", validationf("invalid asset id %q", raw)
	}
	return raw, "", nil
}

func fmtFloat(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }

var _ = fmt.Sprintf
