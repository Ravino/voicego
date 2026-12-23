package pluginmgr

import (
	"encoding/json"
	"path/filepath"
	"sort"
	"strings"

	"voicego/internal/hostcompat"
	enginehost "voicego/internal/plugin"
)

// pluginViewMeta is the shared additive metadata used by search, list and
// info views for one catalog/local plugin.
type pluginViewMeta struct {
	Version          string
	License          string
	LicenseURL       string
	LicenseClass     string
	SourceURL        string
	SourceRevision   string
	BuildRecipe      string
	Size             int64
	HostRequirements *hostcompat.HostRequirements
	Compatible       bool
	// CompatibilityKnown is true only when catalog version metadata allowed
	// host compatibility to be evaluated. Installed-only or local plugins
	// without a catalog entry have unknown compatibility.
	CompatibilityKnown bool
	Unmet              []hostcompat.Rejection
	Rejected           []hostcompat.Rejection
	Voices             *ManifestVoices
	Assets             []AssetView
}

func sortedCatalogVersions(p *CatalogPlugin) []string {
	if p == nil {
		return nil
	}
	vers := make([]string, 0, len(p.Versions))
	for v := range p.Versions {
		vers = append(vers, v)
	}
	sort.Slice(vers, func(i, j int) bool {
		pi, ei := ParseSemVer(vers[i])
		pj, ej := ParseSemVer(vers[j])
		if ei == nil && ej == nil {
			if c := CompareSemVer(pi, pj); c != 0 {
				return c > 0
			}
		}
		return vers[i] > vers[j]
	})
	return vers
}

func versionPolicyUnmet(cv *CatalogVersion, hostVersion string) []string {
	var unmet []string
	if cv == nil {
		return []string{"missing version metadata"}
	}
	if cv.EngineProtocol != nil {
		if cv.EngineProtocol.Major != ManifestHostMajor || cv.EngineProtocol.MinMinor > ManifestHostMinor {
			unmet = append(unmet, "requires an incompatible engine protocol version")
		}
	}
	if cv.MinVoicego != "" {
		host, err := ParseSemVer(hostVersion)
		if err != nil {
			host, _ = ParseSemVer("2.7.0")
		}
		need, err := ParseSemVer(cv.MinVoicego)
		if err != nil || CompareSemVer(host, need) < 0 {
			unmet = append(unmet, "requires voicego >= "+cv.MinVoicego)
		}
	}
	return unmet
}

// selectPluginVersionForView chooses the newest version that is both policy
// compatible and has a host-compatible bundle artifact. When no version is
// compatible it returns the newest version with its unmet reasons for display.
func selectPluginVersionForView(m *Manager, host hostcompat.HostProfile, key string, p *CatalogPlugin) (string, *CatalogVersion, AssetView) {
	if p == nil {
		return "", nil, AssetView{Compatible: true}
	}
	vers := sortedCatalogVersions(p)
	hostVersion := ""
	if m != nil {
		hostVersion = m.Version
	}
	for _, vstr := range vers {
		cv := p.Versions[vstr]
		if !VersionCompatible(&cv, hostVersion) {
			continue
		}
		va := versionAssetView(host, key, vstr, &cv, p.DisplayName, p.Description)
		if va.Compatible {
			return vstr, &cv, va
		}
	}
	if len(vers) == 0 {
		return "", nil, AssetView{Compatible: true}
	}
	vstr := vers[0]
	cv := p.Versions[vstr]
	va := versionAssetView(host, key, vstr, &cv, p.DisplayName, p.Description)
	if policyUnmet := versionPolicyUnmet(&cv, hostVersion); len(policyUnmet) > 0 {
		va.Compatible = false
		va.Chosen = nil
		va.Unmet = append(va.Unmet, hostcompat.Rejection{
			Variant: "policy", Order: len(cv.Assets) + 1, Unmet: policyUnmet,
		})
		va.Rejected = append(va.Rejected, hostcompat.Rejection{
			Variant: "policy", Order: len(cv.Assets) + 1, Unmet: policyUnmet,
		})
		if va.Message == "" {
			va.Message = strings.Join(policyUnmet, "; ")
		}
	}
	return vstr, &cv, va
}

func manifestFileSize(mf *Manifest) int64 {
	if mf == nil {
		return 0
	}
	var total int64
	for _, f := range mf.Files {
		total += f.Size
	}
	return total
}

func decodeCatalogVoices(raw json.RawMessage) *ManifestVoices {
	if len(raw) == 0 {
		return nil
	}
	var v ManifestVoices
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil
	}
	return &v
}

// viewManifest loads plugin.json for an installed or discovered engine
// without verification side effects.
func (m *Manager) viewManifest(engine string, l *Ledger, d enginehost.Discovered, discovered bool) (*Manifest, string) {
	dir := ""
	if l != nil && l.Active != "" {
		dir = versionDir(m, engine, l.Active)
	} else if discovered {
		if vd, _ := m.inferVersionDir(d.ExecPath(), engine); vd != "" {
			dir = vd
		} else if d.ExecPath() != "" {
			dir = filepath.Dir(d.ExecPath())
		}
	}
	if dir == "" {
		return nil, ""
	}
	data, ok, err := readRegularFile(filepath.Join(dir, archiveManifestName))
	if err != nil || !ok {
		return nil, dir
	}
	mf, perr := ParseManifest(data)
	if perr != nil {
		return nil, dir
	}
	return mf, dir
}

func buildPluginAssetSummaryViews(m *Manager, host hostcompat.HostProfile, idx *IndexResult, rootState *RootConfigState, engine string, p *CatalogPlugin, manifest *Manifest, manifestVersion, installedVersion, versionDir string, installed bool) []AssetView {
	if m == nil || engine == "" {
		return []AssetView{}
	}
	var descs []CatalogAssetDescriptor
	filterManifest := manifest
	if p != nil {
		switch {
		case manifest != nil:
			if manifest.SchemaVersion >= 2 && manifest.Assets != nil {
				descs = applicableAssetDescriptors(p.Assets, manifest, m.Version)
			}
		case !installed:
			ver := manifestVersion
			if ver == "" {
				ver = installedVersion
			}
			if ver == "" {
				var got string
				descs, got = catalogPluginDescriptorsForList(m, idx, p, engine, "")
				ver = got
			} else {
				filterManifest = &Manifest{SchemaVersion: ManifestSchemaVersion, Engine: engine, PluginVersion: ver}
				descs = applicableAssetDescriptors(p.Assets, filterManifest, m.Version)
			}
			_ = ver
		}
	}
	al, lerr := LoadAssetLedger(m.Paths, engine)
	if lerr != nil {
		al = nil
	}
	if al == nil && (installed || len(descs) > 0) {
		al = cloneAssetLedger(nil, engine)
	}
	views := []AssetView{}
	seen := map[string]bool{}
	if len(descs) > 0 {
		canFull := filterManifest != nil && filterManifest.SchemaVersion >= 2 && filterManifest.Assets != nil
		if canFull {
			env := &assetEnv{
				m: m, engine: engine, manifest: filterManifest, pluginVersion: manifestVersion,
				catalog: idx, pluginCatalog: p, descriptors: descs, host: host,
				assetLedger: al, rootState: rootState,
			}
			if idx != nil {
				env.trust = idx.AssetTrust()
			}
			if manifest != nil && versionDir != "" {
				env.template, _ = readInstalledTemplate(versionDir, manifest)
			}
			env.configPath = configPathFor(m, rootState, engine)
			data, exists, rerr := readFileIfExists(env.configPath)
			if rerr == nil && exists {
				env.cfgExists = true
				env.cfgData = data
			} else {
				env.cfgData = env.template
			}
			env.cfgDoc = decodeConfigMap(env.cfgData)
			for _, d := range sortDescriptors(descs) {
				views = append(views, env.assetViewForDescriptor(d))
				seen[d.ID] = true
			}
		} else {
			for _, d := range sortDescriptors(descs) {
				views = append(views, descriptorSelectionView(m, host, idx, engine, d))
				seen[d.ID] = true
			}
		}
	}
	var extra []AssetView
	if al != nil {
		env := &assetEnv{m: m, engine: engine, host: host, assetLedger: al}
		for id, e := range al.Assets {
			if e == nil || seen[id] {
				continue
			}
			extra = append(extra, env.ledgerOnlyView(id, e))
		}
		sort.SliceStable(extra, func(i, j int) bool { return extra[i].ID < extra[j].ID })
		views = append(views, extra...)
	}
	return views
}

func buildPluginViewMeta(m *Manager, host hostcompat.HostProfile, idx *IndexResult, rootState *RootConfigState, engine, key string, p *CatalogPlugin, manifest *Manifest, manifestVersion, installedVersion, versionDir string, installed bool) pluginViewMeta {
	meta := pluginViewMeta{}
	keyID := key
	if keyID == "" {
		keyID = engine
	}
	if p != nil {
		vstr, cv, va := selectPluginVersionForView(m, host, keyID, p)
		if cv != nil {
			meta.Version = vstr
			meta.License, meta.LicenseURL, meta.LicenseClass = va.License, va.LicenseURL, va.LicenseClass
			meta.SourceURL, meta.SourceRevision, meta.BuildRecipe = va.SourceURL, va.SourceRevision, va.BuildRecipe
			meta.Size = va.Size
			meta.HostRequirements = cloneHostRequirements(va.HostRequirements)
			meta.Compatible = va.Compatible
			meta.CompatibilityKnown = true
			meta.Unmet = append([]hostcompat.Rejection(nil), va.Unmet...)
			meta.Rejected = append([]hostcompat.Rejection(nil), va.Rejected...)
			meta.Voices = decodeCatalogVoices(cv.Voices)
		}
	}
	if meta.Version == "" {
		meta.Version = manifestVersion
		if meta.Version == "" && manifest != nil {
			meta.Version = manifest.PluginVersion
		}
		if meta.Version == "" {
			meta.Version = installedVersion
		}
	}
	if meta.Voices == nil && manifest != nil {
		meta.Voices = manifest.Voices
	}
	if manifest != nil {
		if meta.SourceURL == "" && manifest.Source != nil {
			meta.SourceURL = manifest.Source.URL
		}
		if meta.SourceRevision == "" && manifest.Source != nil {
			meta.SourceRevision = manifest.Source.Revision
		}
		if meta.Size == 0 {
			meta.Size = manifestFileSize(manifest)
		}
	}
	if meta.Version == "" {
		meta.Version = manifestVersion
	}
	meta.Assets = buildPluginAssetSummaryViews(m, host, idx, rootState, engine, p, manifest, manifestVersion, installedVersion, versionDir, installed)
	return meta
}

func assetViewMatchesQuery(v AssetView, q string) bool {
	hay := []string{v.ID, v.Kind, v.DisplayName, v.Description, v.Language, v.Voice,
		v.AssetVersion, v.PluginVersion, v.License, v.LicenseClass, v.SourceURL, v.SourceRevision}
	hay = append(hay, v.Tags...)
	for _, s := range hay {
		if strings.Contains(strings.ToLower(s), q) {
			return true
		}
	}
	return false
}

func voicesMatchQuery(v *ManifestVoices, q string) bool {
	if v == nil {
		return false
	}
	for _, item := range v.Items {
		for _, s := range []string{item.Name, item.Language, item.Variant, item.Gender} {
			if strings.Contains(strings.ToLower(s), q) {
				return true
			}
		}
	}
	return strings.Contains(strings.ToLower(v.Mode), q)
}

func filterAssetViewsBySelectors(assets []AssetView, kinds map[string]bool, language, voice string) ([]AssetView, bool) {
	active := len(kinds) > 0 || strings.TrimSpace(language) != "" || strings.TrimSpace(voice) != ""
	if !active {
		return append([]AssetView(nil), assets...), false
	}
	lang := strings.TrimSpace(language)
	voiceName := strings.TrimSpace(voice)
	out := make([]AssetView, 0, len(assets))
	for _, v := range assets {
		if len(kinds) > 0 && !kinds[strings.ToLower(v.Kind)] {
			continue
		}
		if lang != "" && !strings.EqualFold(strings.TrimSpace(v.Language), lang) {
			continue
		}
		if voiceName != "" && !strings.EqualFold(strings.TrimSpace(v.Voice), voiceName) {
			continue
		}
		out = append(out, v)
	}
	return out, true
}

func compatibleAssetViews(assets []AssetView) []AssetView {
	out := make([]AssetView, 0, len(assets))
	for _, v := range assets {
		if v.Compatible {
			out = append(out, v)
		}
	}
	return out
}

// matchPluginView applies query and asset filters shared by search and list.
// It returns the filtered asset views and whether the plugin matches.
func matchPluginView(opts SearchOptions, engine, displayName, description string, tags []string, sourceRepo, publisher string, meta *pluginViewMeta) ([]AssetView, bool) {
	viewOpts := SearchOptions{
		Query: opts.Query, Kind: opts.Kind, Language: opts.Language, Voice: opts.Voice,
		Compatible: opts.Compatible,
	}
	return matchPluginMeta(viewOpts, engine, displayName, description, tags, sourceRepo, publisher, meta)
}

func matchPluginMeta(opts SearchOptions, engine, displayName, description string, tags []string, sourceRepo, publisher string, meta *pluginViewMeta) ([]AssetView, bool) {
	assets := []AssetView{}
	if meta != nil {
		assets = meta.Assets
	}
	kinds := parseAssetKinds(strings.ToLower(strings.TrimSpace(opts.Kind)))
	selected, assetSelector := filterAssetViewsBySelectors(assets, kinds, opts.Language, opts.Voice)
	if assetSelector && len(selected) == 0 {
		return nil, false
	}
	if opts.Compatible {
		if meta != nil && (!meta.CompatibilityKnown || !meta.Compatible) {
			return nil, false
		}
		selected = compatibleAssetViews(selected)
		if assetSelector && len(selected) == 0 {
			return nil, false
		}
	}
	q := strings.ToLower(strings.TrimSpace(opts.Query))
	if q != "" {
		matched := false
		hay := []string{engine, displayName, description, sourceRepo, publisher}
		hay = append(hay, tags...)
		for _, s := range hay {
			if strings.Contains(strings.ToLower(s), q) {
				matched = true
				break
			}
		}
		if !matched {
			for _, v := range selected {
				if assetViewMatchesQuery(v, q) {
					matched = true
					break
				}
			}
		}
		if !matched && meta != nil && voicesMatchQuery(meta.Voices, q) {
			matched = true
		}
		if !matched {
			return nil, false
		}
	}
	return selected, true
}

func listOptionsAsSearch(opts ListOptions) SearchOptions {
	return SearchOptions{
		Query: opts.Query, Kind: opts.Kind, Language: opts.Language, Voice: opts.Voice,
		Compatible: opts.Compatible, Offline: opts.Offline, Assets: opts.Assets,
	}
}

func applySummaryMeta(s *PluginSummary, meta pluginViewMeta, assets []AssetView) {
	if s == nil {
		return
	}
	s.License, s.LicenseURL, s.LicenseClass = meta.License, meta.LicenseURL, meta.LicenseClass
	s.SourceURL, s.SourceRevision, s.BuildRecipe = meta.SourceURL, meta.SourceRevision, meta.BuildRecipe
	s.Size = meta.Size
	s.HostRequirements = cloneHostRequirements(meta.HostRequirements)
	s.Compatible = meta.Compatible
	s.CompatibilityKnown = meta.CompatibilityKnown
	s.Unmet = append([]hostcompat.Rejection(nil), meta.Unmet...)
	s.Rejected = append([]hostcompat.Rejection(nil), meta.Rejected...)
	s.Voices = meta.Voices
	s.Assets = assets
	s.AssetCount = len(assets)
}
