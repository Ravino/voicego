package pluginmgr

import (
	"strings"

	"voicego/internal/hostcompat"
)

func cloneHostRequirements(in *hostcompat.HostRequirements) *hostcompat.HostRequirements {
	if in == nil {
		return nil
	}
	out := *in
	if in.Libc != nil {
		libc := *in.Libc
		out.Libc = &libc
	}
	if in.GLIBCXXMax != nil {
		s := *in.GLIBCXXMax
		out.GLIBCXXMax = &s
	}
	if in.BundledLibs != nil {
		out.BundledLibs = append([]string(nil), in.BundledLibs...)
	}
	return &out
}

func baseDescriptorView(desc CatalogAssetDescriptor) AssetView {
	return AssetView{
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
	}
}

func selectionRejections(sel *hostcompat.Selection) []hostcompat.Rejection {
	if sel == nil {
		return nil
	}
	return append([]hostcompat.Rejection(nil), sel.Rejected...)
}

func selectionErrorRejections(err error) []hostcompat.Rejection {
	var se *hostcompat.SelectionError
	if err != nil && selectionErrorAs(err, &se) {
		return append([]hostcompat.Rejection(nil), se.Rejected...)
	}
	return nil
}

// selectionErrorAs is a tiny indirection so version and descriptor views use
// the same extraction logic without importing errors at every call site.
func selectionErrorAs(err error, target **hostcompat.SelectionError) bool {
	for err != nil {
		if se, ok := err.(*hostcompat.SelectionError); ok {
			*target = se
			return true
		}
		type unwrapper interface{ Unwrap() error }
		u, ok := err.(unwrapper)
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

// descriptorRejectedArtifact maps a failed descriptor selection back to the
// actual rejected artifact: the requested variant override when present, else
// the first rejected candidate in deterministic sorted order.
func descriptorRejectedArtifact(desc CatalogAssetDescriptor, opts map[string]any, sel *hostcompat.Selection, err error) *CatalogArtifact {
	ordered := sortCatalogArtifacts(desc.Artifacts)
	if len(ordered) == 0 {
		return nil
	}
	if want := optionStringValue(opts, "variant"); want != "" {
		for i := range ordered {
			if ordered[i].Variant == want {
				return &ordered[i]
			}
		}
	}
	rejected := selectionRejections(sel)
	if len(rejected) == 0 {
		rejected = selectionErrorRejections(err)
	}
	if len(rejected) > 0 {
		best := rejected[0]
		for _, r := range rejected[1:] {
			if r.Order < best.Order {
				best = r
			}
		}
		if best.Order >= 1 && best.Order <= len(ordered) && ordered[best.Order-1].Variant == best.Variant {
			a := ordered[best.Order-1]
			return &a
		}
		for i := range ordered {
			if ordered[i].Variant == best.Variant {
				return &ordered[i]
			}
		}
	}
	a := ordered[0]
	return &a
}

func applyDescriptorCompatibility(env *assetEnv, v *AssetView, desc CatalogAssetDescriptor, opts map[string]any) (CatalogArtifact, bool, error) {
	art, sel, _, err := env.selectArtifact(desc, opts)
	if err == nil {
		v.Compatible = true
		v.HostRequirements = cloneHostRequirements(&art.HostRequirements)
		v.Chosen = artifactView(art)
		v.Rejected = selectionRejections(sel)
		v.Unmet = nil
		v.Size = art.Size
		v.Variant = art.Variant
		v.Format = art.Format
		return art, true, nil
	}
	v.Compatible = false
	v.Chosen = nil
	v.Unmet = selectionErrorRejections(err)
	v.Rejected = append([]hostcompat.Rejection(nil), v.Unmet...)
	if a := descriptorRejectedArtifact(desc, opts, sel, err); a != nil {
		v.HostRequirements = cloneHostRequirements(&a.HostRequirements)
		v.Size = a.Size
		v.Variant = a.Variant
		v.Format = a.Format
	}
	return CatalogArtifact{}, false, err
}

func applyCacheState(m *Manager, v *AssetView, art CatalogArtifact) {
	if m == nil {
		return
	}
	cs, _, cerr := cacheStateFor(m, art)
	if cerr == nil && cs != "" {
		v.CacheState = cs
		v.Cached = cs == AssetStateCached
	}
}

// descriptorSelectionView builds a host-compatible asset view for a catalog
// plugin descriptor without an installed manifest or ledger state. It is used
// by search/list/info for catalog-only plugins.
func descriptorSelectionView(m *Manager, host hostcompat.HostProfile, idx *IndexResult, engine string, desc CatalogAssetDescriptor) AssetView {
	v := baseDescriptorView(desc)
	env := &assetEnv{m: m, engine: engine, host: host, catalog: idx, descriptors: []CatalogAssetDescriptor{desc}}
	if idx != nil {
		env.trust = idx.AssetTrust()
	}
	art, ok, aerr := applyDescriptorCompatibility(env, &v, desc, nil)
	if ok {
		applyCacheState(m, &v, art)
		v.State = AssetStateAvailable
		if v.Cached {
			v.State = AssetStateCached
		}
	} else {
		v.State = AssetStateConflict
		if aerr != nil {
			v.Message = aerr.Error()
		}
	}
	return v
}

// versionAssetView builds a plugin release (version bundle) summary view with
// host compatibility computed from its catalog artifacts.
func versionAssetView(host hostcompat.HostProfile, key string, version string, cv *CatalogVersion, displayName, description string) AssetView {
	v := AssetView{
		ID: key, Kind: "plugin", DisplayName: displayName, Description: description,
		AssetVersion: version, PluginVersion: version, State: AssetStateAvailable,
	}
	if cv == nil {
		v.State = AssetStateConflict
		v.Message = "version metadata is unavailable"
		return v
	}
	v.License, v.LicenseURL, v.LicenseClass = cv.License, cv.LicenseURL, cv.LicenseClass
	v.SourceURL, v.SourceRevision, v.BuildRecipe = cv.SourceURL, cv.SourceRevision, cv.BuildRecipe
	chosen, sel, _, err := SelectAssetForHost(cv, host, "")
	if err == nil && chosen != nil {
		v.Compatible = true
		hr := hostcompat.HostRequirements{}
		if chosen.HostRequirements != nil {
			hr = *chosen.HostRequirements
		}
		v.HostRequirements = cloneHostRequirements(&hr)
		v.Chosen = artifactView(CatalogArtifact{
			Variant: chosen.Variant, OS: chosen.OS, Arch: chosen.Arch, URL: chosen.URL,
			SHA256: chosen.SHA256, Size: chosen.Size, Format: chosen.Format, HostRequirements: hr,
		})
		v.Rejected = selectionRejections(sel)
		v.Size = chosen.Size
		v.Variant = chosen.Variant
		v.Format = chosen.Format
		if v.SourceURL == "" {
			v.SourceURL = chosen.URL
		}
		return v
	}
	v.Compatible = false
	v.Rejected = selectionErrorRejections(err)
	v.Unmet = append([]hostcompat.Rejection(nil), v.Rejected...)
	ordered := versionAssetsForHost(cv, "")
	var rejected *CatalogAsset
	if len(v.Rejected) > 0 {
		best := v.Rejected[0]
		for _, r := range v.Rejected[1:] {
			if r.Order < best.Order {
				best = r
			}
		}
		if best.Order >= 1 && best.Order <= len(ordered) && ordered[best.Order-1].Variant == best.Variant {
			a := ordered[best.Order-1]
			rejected = &a
		} else {
			for i := range ordered {
				if ordered[i].Variant == best.Variant {
					a := ordered[i]
					rejected = &a
					break
				}
			}
		}
	}
	if rejected == nil && len(ordered) > 0 {
		a := ordered[0]
		rejected = &a
	}
	if rejected == nil && len(cv.Assets) > 0 {
		a := cv.Assets[0]
		rejected = &a
	}
	if rejected != nil {
		v.HostRequirements = cloneHostRequirements(rejected.HostRequirements)
		v.Size = rejected.Size
		v.Variant = rejected.Variant
		v.Format = rejected.Format
		if v.SourceURL == "" {
			v.SourceURL = rejected.URL
		}
	}
	if err != nil {
		v.Message = err.Error()
	}
	return v
}

func catalogDescriptorViews(m *Manager, host hostcompat.HostProfile, idx *IndexResult, engine string, manifest *Manifest, pluginVersion string, p *CatalogPlugin) []AssetView {
	if p == nil {
		return []AssetView{}
	}
	filterManifest := manifest
	if filterManifest == nil && strings.TrimSpace(pluginVersion) != "" {
		filterManifest = &Manifest{SchemaVersion: ManifestSchemaVersion, PluginVersion: pluginVersion}
	}
	descs := applicableAssetDescriptors(p.Assets, filterManifest, m.Version)
	views := make([]AssetView, 0, len(descs))
	for _, d := range sortDescriptors(descs) {
		views = append(views, descriptorSelectionView(m, host, idx, engine, d))
	}
	return views
}
