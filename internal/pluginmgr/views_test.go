package pluginmgr

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	enginehost "voicego/internal/plugin"
	"voicego/internal/runtime"
)

func infoBetaBundle(t *testing.T, e *testEnv, version string) string {
	t.Helper()
	b, _ := e.bundle(bundleSpec{
		Engine:  "beta",
		Version: version,
		Sign:    true,
		Schema: &enginehost.PluginConfigSchema{
			Schema:         1,
			AdditionalKeys: true,
			Fields: []enginehost.PluginConfigField{
				{Key: "voice", Type: "string", Required: true, Description: "Voice name", Group: "voice"},
				{Key: "rate", Type: "integer", Description: "Speaking rate"},
			},
		},
		Voices: &ManifestVoices{
			Mode:  "enumerated",
			Items: []ManifestVoice{{Name: "en", Language: "en"}},
		},
		Runtime: &ManifestRuntime{
			Requirements: []Requirement{{
				ID:         "opt-lib",
				Kind:       "library",
				Soname:     "libvoicego-missing-test.so.9",
				ProvidedBy: []string{"system"},
				Optional:   true,
			}},
			ModelRequirements: json.RawMessage(`[{"id":"beta-model","kind":"model_dir","hint_url":"https://example.test/model"}]`),
		},
	})
	return b
}

func TestViewsSearchListInfoCatalogAndInstalled(t *testing.T) {
	e := newTestEnv(t)
	v1 := infoBetaBundle(t, e, "1.0.0")
	b2, _ := e.bundle(bundleSpec{Engine: "beta", Version: "2.0.0", Sign: true})
	gammaBundlePath, _ := e.bundle(bundleSpec{Engine: "gamma", Version: "3.0.0", Sign: true})
	cat := buildCatalogFixture(t,
		catalogPluginSpec{
			Key:          "beta",
			DisplayName:  "Catalog Beta",
			Description:  "Beta plugin",
			PublisherKey: e.pubB64,
			SourceRepo:   "https://example.test/repo",
			Versions:     map[string]string{"1.0.0": v1, "2.0.0": b2},
		},
		catalogPluginSpec{
			Key:               "gamma",
			DisplayName:       "Catalog Gamma",
			Description:       "Gamma plugin",
			PublisherKey:      e.pubB64,
			SourceRepo:        "https://example.test/gamma",
			Versions:          map[string]string{"3.0.0": gammaBundlePath},
			Voices:            json.RawMessage(`{"mode":"enumerated","items":[{"name":"gamma-en","language":"en"}]}`),
			ConfigSchema:      json.RawMessage(`{"schema":1,"fields":[{"key":"speed","type":"integer"}]}`),
			ModelRequirements: json.RawMessage(`[{"id":"gamma-model","kind":"model_dir"}]`),
		},
	)
	idx, _, _ := e.catalog(cat, true)
	mgr := catalogMgr(e, idx)

	// Install beta 1.0.0 so an upgrade to the catalog's 2.0.0 is visible.
	_, err := mgr.Install(t.Context(), InstallRequest{Name: "beta", Version: "1.0.0", NoReload: true})
	requireNoError(t, err, "install beta 1.0.0")

	// Search annotates installed state and upgrade availability.
	sres, err := mgr.Search(t.Context(), SearchOptions{Query: "bet"})
	requireNoError(t, err, "search bet")
	if sres.Query != "bet" || sres.Catalog == nil || sres.Catalog.SignedKeyID != e.keyID || sres.Catalog.Unsigned {
		t.Fatalf("search result = %+v", sres)
	}
	if len(sres.Plugins) != 1 {
		t.Fatalf("search plugins = %+v", sres.Plugins)
	}
	se := sres.Plugins[0]
	if se.Engine != "beta" || se.DisplayName != "Catalog Beta" || se.Description != "Beta plugin" {
		t.Fatalf("search entry = %+v", se)
	}
	if se.LatestVersion != "2.0.0" || !se.Installed || se.InstalledVersion != "1.0.0" || !se.UpgradeAvailable {
		t.Fatalf("search installed state = %+v", se)
	}
	if se.SourceRepo != "https://example.test/repo" || se.PublisherKey != e.pubB64 {
		t.Fatalf("search provenance = %+v", se)
	}
	sres, err = mgr.Search(t.Context(), SearchOptions{Query: "no-such-plugin"})
	requireNoError(t, err, "search no match")
	if len(sres.Plugins) != 0 {
		t.Fatalf("search no-match plugins = %+v", sres.Plugins)
	}

	// List without --available omits catalog entries and lists root-config
	// engines alongside managed plugins.
	lres, err := mgr.List(t.Context(), ListOptions{Installed: true})
	requireNoError(t, err, "list installed")
	if lres.Catalog != nil {
		t.Fatalf("list without --available returned catalog: %+v", lres.Catalog)
	}
	if lres.Runtime == nil || lres.Runtime.Present {
		t.Fatalf("list runtime = %+v", lres.Runtime)
	}
	byEngine := map[string]*PluginSummary{}
	for i := range lres.Plugins {
		byEngine[lres.Plugins[i].Engine] = &lres.Plugins[i]
	}
	beta := byEngine["beta"]
	if beta == nil || !beta.Managed || !beta.Installed || beta.Status != LedgerStatusActive {
		t.Fatalf("list beta = %+v", beta)
	}
	if beta.ActiveVersion != "1.0.0" || beta.Version != "1.0.0" || beta.PreviousVersion != "" {
		t.Fatalf("list beta versions = %+v", beta)
	}
	if !beta.Signed || beta.KeyID != e.keyID || beta.Source == nil || beta.Source.Repo != "https://example.test/repo" {
		t.Fatalf("list beta provenance = %+v", beta)
	}
	if beta.VersionDir != e.versionDir("beta", "1.0.0") || beta.SymlinkTarget != symlinkTargetFor("beta", "1.0.0") {
		t.Fatalf("list beta paths = %+v", beta)
	}
	if beta.Config == nil || !beta.Config.DropInExists || !beta.Config.DropInManaged || !beta.Config.DropInMatchesLedger || beta.Config.DropInModified {
		t.Fatalf("list beta config = %+v", beta.Config)
	}
	if !beta.Configured || beta.Config.Governing != "dropin" || beta.Broken {
		t.Fatalf("list beta flags = %+v", beta)
	}
	alpha := byEngine["alpha"]
	if alpha == nil || alpha.Status != "root-config" || !alpha.Configured || alpha.Installed || alpha.Managed {
		t.Fatalf("list alpha = %+v", alpha)
	}
	if alpha.Config == nil || !alpha.Config.RootEntry || alpha.Config.Governing != "root" || alpha.Config.ConfigRef != e.alphaPath {
		t.Fatalf("list alpha config = %+v", alpha.Config)
	}

	// List --installed --available adds catalog-only entries and upgrade info.
	lres, err = mgr.List(t.Context(), ListOptions{Installed: true, Available: true})
	requireNoError(t, err, "list available")
	if lres.Catalog == nil || lres.Catalog.SignedKeyID != e.keyID {
		t.Fatalf("list catalog = %+v", lres.Catalog)
	}
	byEngine = map[string]*PluginSummary{}
	for i := range lres.Plugins {
		byEngine[lres.Plugins[i].Engine] = &lres.Plugins[i]
	}
	beta = byEngine["beta"]
	if beta == nil || beta.AvailableVersion != "2.0.0" || !beta.UpgradeAvailable {
		t.Fatalf("list beta available = %+v", beta)
	}
	gamma := byEngine["gamma"]
	if gamma == nil || gamma.Status != "available" || gamma.Installed || gamma.Managed {
		t.Fatalf("list gamma = %+v", gamma)
	}
	if gamma.DisplayName != "Catalog Gamma" || gamma.Description != "Gamma plugin" || gamma.AvailableVersion != "3.0.0" {
		t.Fatalf("list gamma catalog fields = %+v", gamma)
	}

	// Info for the installed plugin exposes manifest, schema, licenses,
	// requirements, config state, paths and catalog metadata.
	ires, err := mgr.Info(t.Context(), "beta", InfoOptions{})
	requireNoError(t, err, "info beta")
	if ires.Engine != "beta" || !ires.Installed || !ires.Managed || !ires.Configured || ires.Status != LedgerStatusActive {
		t.Fatalf("info beta = %+v", ires)
	}
	if ires.ActiveVersion != "1.0.0" || ires.PreviousVersion != "" || ires.Version != "1.0.0" {
		t.Fatalf("info beta versions = %+v", ires)
	}
	if !ires.Signed || ires.KeyID != e.keyID || ires.Source == nil || ires.Source.Size == 0 {
		t.Fatalf("info beta provenance = %+v", ires)
	}
	if ires.SymlinkTarget != symlinkTargetFor("beta", "1.0.0") || ires.BinaryPath != filepath.Join(e.versionDir("beta", "1.0.0"), "voicego-engine-beta") {
		t.Fatalf("info beta paths = %+v", ires)
	}
	if ires.Manifest == nil || !ires.Manifest.Verified || !ires.Manifest.Signed || ires.Manifest.KeyID != e.keyID {
		t.Fatalf("info beta manifest = %+v", ires.Manifest)
	}
	if ires.Manifest.Engine != "beta" || ires.Manifest.PluginVersion != "1.0.0" || ires.Manifest.FileCount != 3 || ires.Manifest.ManifestSHA256 == "" {
		t.Fatalf("info beta manifest fields = %+v", ires.Manifest)
	}
	if ires.Manifest.EngineDefaults == nil || ires.Manifest.EngineDefaults.ConfigTemplate != "beta.toml" {
		t.Fatalf("info beta manifest defaults = %+v", ires.Manifest.EngineDefaults)
	}
	if ires.SchemaSummary == nil || ires.SchemaSummary.SchemaVersion != 1 || !ires.SchemaSummary.Supported || !ires.SchemaSummary.AdditionalKeys || ires.SchemaSummary.FieldCount != 2 {
		t.Fatalf("info beta schema summary = %+v", ires.SchemaSummary)
	}
	if len(ires.SchemaSummary.Fields) != 2 || ires.SchemaSummary.Fields[0].Key != "voice" || !ires.SchemaSummary.Fields[0].Required || ires.SchemaSummary.Fields[1].Group != "" {
		t.Fatalf("info beta schema fields = %+v", ires.SchemaSummary.Fields)
	}
	if ires.Voices == nil || ires.Voices.Mode != "enumerated" || len(ires.Voices.Items) != 1 || ires.Voices.Items[0].Name != "en" {
		t.Fatalf("info beta voices = %+v", ires.Voices)
	}
	if len(ires.Licenses) != 1 || ires.Licenses[0].RelativePath != "beta-LICENSE.txt" || !ires.Licenses[0].Present || ires.Licenses[0].Size == 0 {
		t.Fatalf("info beta licenses = %+v", ires.Licenses)
	}
	if ires.Requirements == nil || len(ires.Requirements.Requirements) != 1 {
		t.Fatalf("info beta requirements = %+v", ires.Requirements)
	}
	req := ires.Requirements.Requirements[0]
	if req.ID != "opt-lib" || !req.Optional || req.Satisfied || len(ires.Requirements.Missing) != 0 {
		t.Fatalf("info beta requirement entry = %+v report=%+v", req, ires.Requirements)
	}
	if len(ires.ModelRequirements) == 0 || !strings.Contains(string(ires.ModelRequirements), "beta-model") {
		t.Fatalf("info beta model requirements = %s", ires.ModelRequirements)
	}
	if ires.Config == nil || ires.Config.Governing != "dropin" || !ires.Config.DropInExists || !ires.Config.DropInManaged || !ires.Config.DropInMatchesLedger || ires.Config.DropInModified {
		t.Fatalf("info beta config = %+v", ires.Config)
	}
	if !ires.Config.ConfigExists || !ires.Config.ConfigSeeded || ires.Config.ConfigModified || ires.Config.ConfigPath != e.paths.EngineConfigPath("beta") {
		t.Fatalf("info beta engine config = %+v", ires.Config)
	}
	if ires.Paths == nil || ires.Paths.PluginsRoot != e.pluginsRoot() || ires.Paths.VersionDir != e.versionDir("beta", "1.0.0") {
		t.Fatalf("info beta paths = %+v", ires.Paths)
	}
	if ires.Paths.Ledger != e.ledgerPath("beta") || ires.Paths.DropIn != e.dropIn("beta") || ires.Paths.CatalogDir != e.paths.CatalogDir() {
		t.Fatalf("info beta path list = %+v", ires.Paths)
	}
	if ires.Pending || ires.Broken || len(ires.BrokenReasons) != 0 {
		t.Fatalf("info beta health = %+v", ires)
	}
	if ires.Catalog == nil || ires.Catalog.Key != "beta" || ires.Catalog.SignedKeyID != e.keyID || ires.Catalog.PublisherKey != e.pubB64 {
		t.Fatalf("info beta catalog = %+v", ires.Catalog)
	}
	if ires.Catalog.LatestCompatible != "2.0.0" || ires.Catalog.Selected == nil || ires.Catalog.Selected.PluginVersion != "2.0.0" {
		t.Fatalf("info beta catalog selection = %+v", ires.Catalog)
	}
	if len(ires.Catalog.Versions) != 2 || ires.Catalog.Versions[0].Version != "2.0.0" || !ires.Catalog.Versions[0].Compatible {
		t.Fatalf("info beta catalog versions = %+v", ires.Catalog.Versions)
	}

	// Info resolves a catalog-only plugin by display name and falls back to
	// catalog voices/model requirements for display.
	ires, err = mgr.Info(t.Context(), "Catalog Gamma", InfoOptions{})
	requireNoError(t, err, "info catalog gamma")
	if ires.Engine != "gamma" || ires.Installed || ires.Managed || ires.Configured || ires.Status != "available" {
		t.Fatalf("info gamma = %+v", ires)
	}
	if ires.DisplayName != "Catalog Gamma" || ires.Description != "Gamma plugin" {
		t.Fatalf("info gamma display = %+v", ires)
	}
	if ires.Catalog == nil || ires.Catalog.Key != "gamma" || ires.Catalog.LatestCompatible != "3.0.0" {
		t.Fatalf("info gamma catalog = %+v", ires.Catalog)
	}
	if ires.Catalog.Selected == nil || len(ires.Catalog.Selected.ConfigSchema) == 0 || !strings.Contains(string(ires.Catalog.Selected.ConfigSchema), `"speed"`) {
		t.Fatalf("info gamma catalog schema = %+v", ires.Catalog.Selected)
	}
	if ires.Voices == nil || len(ires.Voices.Items) != 1 || ires.Voices.Items[0].Name != "gamma-en" {
		t.Fatalf("info gamma catalog voices = %+v", ires.Voices)
	}
	if len(ires.ModelRequirements) == 0 || !strings.Contains(string(ires.ModelRequirements), "gamma-model") {
		t.Fatalf("info gamma model requirements = %s", ires.ModelRequirements)
	}
	if ires.Manifest != nil || ires.Broken {
		t.Fatalf("info gamma manifest/health = %+v", ires)
	}

	// Info resolves a root-configured engine without executing it.
	ires, err = mgr.Info(t.Context(), "alpha", InfoOptions{})
	requireNoError(t, err, "info alpha")
	if ires.Engine != "alpha" || ires.Status != "root-config" || ires.Installed || ires.Managed || !ires.Configured {
		t.Fatalf("info alpha = %+v", ires)
	}
	if ires.Config == nil || !ires.Config.RootEntry || ires.Config.Governing != "root" || !ires.Config.Enabled || !ires.Config.EnabledSet {
		t.Fatalf("info alpha config = %+v", ires.Config)
	}
	if ires.Config.SourcePath != e.rootPath || ires.Config.ConfigRef != e.alphaPath || !ires.Config.ConfigExists {
		t.Fatalf("info alpha config paths = %+v", ires.Config)
	}

	// Unknown plugin and empty query errors.
	_, err = mgr.Info(t.Context(), "no-such-plugin", InfoOptions{})
	assertExitCode(t, err, 3)
	_, err = mgr.Info(t.Context(), "  ", InfoOptions{})
	assertExitCode(t, err, 2)
}

func TestViewsOfflineCacheAndCatalogUnavailable(t *testing.T) {
	e := newTestEnv(t)
	v1 := infoBetaBundle(t, e, "1.0.0")
	cat := buildCatalogFixture(t, catalogPluginSpec{
		Key: "beta", PublisherKey: e.pubB64, SourceRepo: "https://example.test/repo",
		Versions: map[string]string{"1.0.0": v1},
	})
	idx, _, _ := e.catalog(cat, true)
	mgr := catalogMgr(e, idx)

	// First fetch populates the verified cache.
	sres, err := mgr.Search(t.Context(), SearchOptions{})
	requireNoError(t, err, "search online")
	if sres.Catalog == nil || sres.Catalog.FromCache {
		t.Fatalf("online catalog = %+v", sres.Catalog)
	}

	// Remove the source: offline search uses the re-verified cache.
	requireNoError(t, os.Remove(idx), "remove catalog index")
	requireNoError(t, os.Remove(idx+".sig"), "remove catalog signature")
	sres, err = mgr.Search(t.Context(), SearchOptions{Offline: true})
	requireNoError(t, err, "search offline cache")
	if sres.Catalog == nil || !sres.Catalog.FromCache || sres.Catalog.SignedKeyID != e.keyID {
		t.Fatalf("offline catalog = %+v", sres.Catalog)
	}
	foundOffline := false
	for _, w := range sres.Warnings {
		if strings.Contains(w, "offline mode: using cached catalog") {
			foundOffline = true
		}
	}
	if !foundOffline {
		t.Fatalf("offline warnings = %v", sres.Warnings)
	}
	if len(sres.Plugins) != 1 || sres.Plugins[0].Engine != "beta" {
		t.Fatalf("offline plugins = %+v", sres.Plugins)
	}

	// Info offline resolves a catalog-only plugin from the cache.
	ires, err := mgr.Info(t.Context(), "beta", InfoOptions{Offline: true})
	requireNoError(t, err, "info beta offline")
	if ires.Engine != "beta" || ires.Status != "available" || ires.Catalog == nil || !ires.Catalog.FromCache {
		t.Fatalf("info beta offline = %+v", ires)
	}
}

func TestViewsRuntimeAndPendingBrokenState(t *testing.T) {
	t.Run("runtime restart pending", func(t *testing.T) {
		e := newTestEnv(t)
		bundle := infoBetaBundle(t, e, "1.0.0")
		mgr := verifiedManager(e, func(o *Options) { o.CatalogURL = filepath.Join(e.parent, "missing-index.json") })
		_, err := mgr.Install(t.Context(), InstallRequest{File: bundle, NoReload: true})
		requireNoError(t, err, "install beta")
		rt := e.writeRuntimeFixture(t, 4)

		lres, err := mgr.List(t.Context(), ListOptions{Installed: true})
		requireNoError(t, err, "list with runtime")
		if lres.Runtime == nil || !lres.Runtime.Present || !lres.Runtime.Verified || lres.Runtime.Stale {
			t.Fatalf("runtime = %+v", lres.Runtime)
		}
		if lres.Runtime.PID != rtTestPID || lres.Runtime.ConfigPath != e.rootPath || !lres.Runtime.ConfigMatches {
			t.Fatalf("runtime identity = %+v", lres.Runtime)
		}
		if !lres.Runtime.RestartPending || lres.Runtime.CurrentDigest == "" {
			t.Fatalf("runtime digest = %+v", lres.Runtime)
		}
		for _, p := range lres.Plugins {
			if p.Engine == "beta" && !p.RestartPending {
				t.Fatalf("beta summary restart_pending false: %+v", p)
			}
		}

		rootState, err := LoadRootState(t.Context(), e.rootPath)
		requireNoError(t, err, "load root state")
		cur := rootState.Loaded.Digest()
		rt.ConfigDigest = cur
		requireNoError(t, runtime.WriteRuntimeFile(e.paths.RuntimeFile(), rt), "rewrite runtime digest")
		lres, err = mgr.List(t.Context(), ListOptions{})
		requireNoError(t, err, "list matching digest")
		if lres.Runtime.RestartPending || !lres.Runtime.ConfigMatches || lres.Runtime.ConfigDigest != cur {
			t.Fatalf("runtime matching digest = %+v", lres.Runtime)
		}
		for _, p := range lres.Plugins {
			if p.RestartPending {
				t.Fatalf("summary restart_pending true with matching digest: %+v", p)
			}
		}

		rt.ConfigPath = filepath.Join(e.parent, "other.toml")
		requireNoError(t, runtime.WriteRuntimeFile(e.paths.RuntimeFile(), rt), "rewrite runtime config path")
		lres, err = mgr.List(t.Context(), ListOptions{})
		requireNoError(t, err, "list mismatched config")
		if lres.Runtime.ConfigMatches || lres.Runtime.ConfigPath != rt.ConfigPath {
			t.Fatalf("runtime mismatched config = %+v", lres.Runtime)
		}

		// The runtime is now irrelevant to the rest of the config digest, but
		// Info reports the same runtime summary.
		ires, err := mgr.Info(t.Context(), "beta", InfoOptions{Offline: true})
		requireNoError(t, err, "info beta with runtime")
		if ires.Runtime == nil || !ires.Runtime.Verified || ires.Runtime.ConfigMatches || ires.RestartPending {
			t.Fatalf("info runtime = %+v restart=%v", ires.Runtime, ires.RestartPending)
		}
	})

	t.Run("catalog unavailable with installed", func(t *testing.T) {
		e := newTestEnv(t)
		bundle, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
		mgr := e.manager(func(o *Options) { o.CatalogURL = filepath.Join(e.parent, "missing-index.json") })
		_, err := mgr.Install(t.Context(), InstallRequest{File: bundle, NoReload: true})
		requireNoError(t, err, "install beta")
		lres, err := mgr.List(t.Context(), ListOptions{Installed: true, Available: true})
		requireNoError(t, err, "list with unavailable catalog")
		if lres.Catalog != nil {
			t.Fatalf("catalog unexpectedly present: %+v", lres.Catalog)
		}
		found := false
		for _, w := range lres.Warnings {
			if strings.Contains(w, "catalog unavailable:") {
				found = true
			}
		}
		if !found {
			t.Fatalf("warnings = %v", lres.Warnings)
		}
		foundBeta := false
		for _, p := range lres.Plugins {
			if p.Engine == "beta" && p.Managed {
				foundBeta = true
			}
		}
		if !foundBeta {
			t.Fatalf("plugins = %+v", lres.Plugins)
		}
		// Info still resolves the installed plugin offline.
		ires, err := mgr.Info(t.Context(), "beta", InfoOptions{Offline: true})
		requireNoError(t, err, "info beta offline")
		if ires.Engine != "beta" || ires.Catalog != nil {
			t.Fatalf("info beta = %+v", ires)
		}
		found = false
		for _, w := range ires.Warnings {
			if strings.Contains(w, "catalog unavailable:") {
				found = true
			}
		}
		if !found {
			t.Fatalf("info warnings = %v", ires.Warnings)
		}
		// Search offline without a cache fails operationally.
		_, err = mgr.Search(t.Context(), SearchOptions{Offline: true})
		assertExitCode(t, err, 1)
	})

	t.Run("unmanaged and broken states", func(t *testing.T) {
		e := newTestEnv(t)
		mgr := e.manager(func(o *Options) { o.CatalogURL = filepath.Join(e.parent, "missing-index.json") })

		// Flat unmanaged engine binary in the plugin directory.
		requireNoError(t, os.MkdirAll(e.pluginsRoot(), 0o755), "mkdir plugins root")
		flatPath := filepath.Join(e.pluginsRoot(), "voicego-engine-flat")
		writeTestFile(t, flatPath, []byte("#!/bin/sh\nexit 0\n"), 0o755)

		// Installed plugin with a corrupt manifest and another with an
		// unreadable ledger.
		bundle, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
		_, err := mgr.Install(t.Context(), InstallRequest{File: bundle, NoReload: true})
		requireNoError(t, err, "install beta")
		writeTestFile(t, filepath.Join(e.versionDir("beta", "1.0.0"), "plugin.json"), []byte("{not json"), 0o644)
		requireNoError(t, os.MkdirAll(e.paths.LedgerDir(), 0o700), "mkdir ledger dir")
		writeTestFile(t, e.ledgerPath("badledger"), []byte("{bad"), 0o600)

		lres, err := mgr.List(t.Context(), ListOptions{Installed: true})
		requireNoError(t, err, "list unmanaged/broken")
		byEngine := map[string]*PluginSummary{}
		for i := range lres.Plugins {
			byEngine[lres.Plugins[i].Engine] = &lres.Plugins[i]
		}
		flat := byEngine["flat"]
		if flat == nil || flat.Status != "unmanaged" || !flat.Installed || flat.Managed || flat.BinaryPath != flatPath {
			t.Fatalf("flat summary = %+v", flat)
		}
		beta := byEngine["beta"]
		if beta == nil || !beta.Broken || beta.Status != LedgerStatusBroken {
			t.Fatalf("beta broken summary = %+v", beta)
		}
		foundParse := false
		for _, r := range beta.BrokenReasons {
			if strings.Contains(r, "plugin.json") {
				foundParse = true
			}
		}
		if !foundParse {
			t.Fatalf("beta broken reasons = %v", beta.BrokenReasons)
		}
		bad := byEngine["badledger"]
		if bad == nil || !bad.Broken || bad.Status != LedgerStatusBroken || len(bad.BrokenReasons) == 0 || !bad.Managed {
			t.Fatalf("badledger summary = %+v", bad)
		}

		// Info exposes unmanaged state and broken verification without
		// executing binaries.
		ires, err := mgr.Info(t.Context(), "flat", InfoOptions{Offline: true})
		requireNoError(t, err, "info flat")
		if ires.Engine != "flat" || ires.Status != "unmanaged" || !ires.Installed || ires.Managed || ires.BinaryPath != flatPath {
			t.Fatalf("info flat = %+v", ires)
		}
		ires, err = mgr.Info(t.Context(), "beta", InfoOptions{Offline: true})
		requireNoError(t, err, "info broken beta")
		if !ires.Broken || ires.Status != LedgerStatusBroken || len(ires.BrokenReasons) == 0 {
			t.Fatalf("info broken beta = %+v", ires)
		}
		if ires.Manifest != nil {
			t.Fatalf("info broken beta manifest = %+v", ires.Manifest)
		}
	})
}

func TestViewsInstalledStateParity(t *testing.T) {
	e := newTestEnv(t)
	engines := []string{"managed", "flat", "versioned", "alpha", "broken"}
	bundles := map[string]string{}
	specs := make([]catalogPluginSpec, 0, len(engines))
	for _, name := range engines {
		bp, _ := e.bundle(bundleSpec{Engine: name, Version: "1.0.0", Sign: true})
		bundles[name] = bp
		specs = append(specs, catalogPluginSpec{
			Key: name, PublisherKey: e.pubB64, SourceRepo: "https://example.test/" + name,
			Versions: map[string]string{"1.0.0": bp},
		})
	}
	cat := buildCatalogFixture(t, specs...)
	idx, _, _ := e.catalog(cat, true)
	mgr := catalogMgr(e, idx)

	_, err := mgr.Install(t.Context(), InstallRequest{File: bundles["managed"], NoReload: true})
	requireNoError(t, err, "install managed")

	requireNoError(t, os.MkdirAll(e.pluginsRoot(), 0o755), "mkdir plugins root")
	flatPath := filepath.Join(e.pluginsRoot(), "voicego-engine-flat")
	writeTestFile(t, flatPath, []byte("#!/bin/sh\nexit 0\n"), 0o755)

	const versionedVer = "1.4.2"
	versionedDir := e.versionDir("versioned", versionedVer)
	versionedBinData := []byte("#!/bin/sh\nexit 0\n")
	versionedLicData := []byte("test license\n")
	versionedBin := filepath.Join(versionedDir, EngineBinaryName("versioned"))
	writeTestFile(t, versionedBin, versionedBinData, 0o755)
	writeTestFile(t, filepath.Join(versionedDir, "versioned-LICENSE.txt"), versionedLicData, 0o644)
	versionedManifest := &Manifest{
		SchemaVersion: ManifestSchemaVersion,
		Engine:        "versioned",
		PluginVersion: versionedVer,
		DisplayName:   "Versioned",
		Publisher:     "Test",
		Source:        &ManifestSource{URL: "https://example.test/plugins/versioned"},
		Compatibility: &ManifestCompatibility{
			EngineProtocol: &EngineProtocolRange{Major: ManifestHostMajor, MinMinor: 0},
			MinVoicego:     "2.7.0",
		},
		Voices: defaultVoices(),
		Files: map[string]ManifestFile{
			EngineBinaryName("versioned"): {
				SHA256: sha256HexBytes(versionedBinData), Size: int64(len(versionedBinData)), Mode: "0755",
			},
			"versioned-LICENSE.txt": {
				SHA256: sha256HexBytes(versionedLicData), Size: int64(len(versionedLicData)), Mode: "0644",
			},
		},
	}
	versionedManifestBytes, err := json.Marshal(versionedManifest)
	requireNoError(t, err, "marshal versioned manifest")
	writeTestFile(t, filepath.Join(versionedDir, archiveManifestName), versionedManifestBytes, 0o644)
	requireNoError(t, os.Symlink(
		filepath.Join("versioned", versionedVer, EngineBinaryName("versioned")),
		filepath.Join(e.pluginsRoot(), EngineBinaryName("versioned")),
	), "versioned activation symlink")

	requireNoError(t, os.MkdirAll(e.paths.LedgerDir(), 0o700), "mkdir ledger dir")
	writeTestFile(t, e.ledgerPath("broken"), []byte("{bad"), 0o600)

	// State of engine "alpha" is root-config-only from the test root config.
	want := map[string]struct {
		installed bool
		managed   bool
		status    string
		version   string
	}{
		"managed":   {true, true, LedgerStatusActive, "1.0.0"},
		"flat":      {true, false, "unmanaged", ""},
		"versioned": {true, false, "unmanaged", versionedVer},
		"alpha":     {false, false, "root-config", ""},
		"broken":    {true, true, LedgerStatusBroken, ""},
	}

	sres, err := mgr.Search(t.Context(), SearchOptions{})
	requireNoError(t, err, "search installed-state parity")
	if len(sres.Plugins) != len(engines) {
		t.Fatalf("search plugins = %+v", sres.Plugins)
	}
	bySearch := map[string]SearchEntry{}
	for _, se := range sres.Plugins {
		bySearch[se.Engine] = se
	}
	for name, w := range want {
		se, ok := bySearch[name]
		if !ok {
			t.Fatalf("search missing %q: %+v", name, sres.Plugins)
		}
		if se.Installed != w.installed || se.Managed != w.managed || se.Status != w.status || se.InstalledVersion != w.version {
			t.Fatalf("search %s = %+v, want %+v", name, se, w)
		}
	}

	// JSON shape includes managed, status and installed_version.
	rawJSON, err := json.Marshal(sres)
	requireNoError(t, err, "marshal search")
	var rawResult struct {
		Plugins []map[string]json.RawMessage `json:"plugins"`
	}
	requireNoError(t, json.Unmarshal(rawJSON, &rawResult), "unmarshal raw search")
	rawByEngine := map[string]map[string]json.RawMessage{}
	for _, p := range rawResult.Plugins {
		var engine string
		requireNoError(t, json.Unmarshal(p["engine"], &engine), "decode raw engine")
		rawByEngine[engine] = p
	}
	for name, w := range want {
		p := rawByEngine[name]
		if _, ok := p["managed"]; !ok {
			t.Fatalf("search JSON %s missing managed: %s", name, p)
		}
		if _, ok := p["status"]; !ok {
			t.Fatalf("search JSON %s missing status: %s", name, p)
		}
		if w.version != "" {
			var got string
			requireNoError(t, json.Unmarshal(p["installed_version"], &got), "decode installed_version")
			if got != w.version {
				t.Fatalf("search JSON %s installed_version = %q, want %q", name, got, w.version)
			}
		}
	}

	lres, err := mgr.List(t.Context(), ListOptions{Installed: true})
	requireNoError(t, err, "list installed-state parity")
	byList := map[string]*PluginSummary{}
	for i := range lres.Plugins {
		byList[lres.Plugins[i].Engine] = &lres.Plugins[i]
	}
	for name, w := range want {
		pl := byList[name]
		if pl == nil {
			t.Fatalf("list missing %q: %+v", name, lres.Plugins)
		}
		ver := pl.ActiveVersion
		if ver == "" {
			ver = pl.Version
		}
		if pl.Installed != w.installed || pl.Managed != w.managed || pl.Status != w.status || ver != w.version {
			t.Fatalf("list %s = %+v, want %+v", name, pl, w)
		}
	}
	if broken := byList["broken"]; broken == nil || !broken.Broken || len(broken.BrokenReasons) == 0 {
		t.Fatalf("list broken = %+v", broken)
	}

	for name, w := range want {
		ires, err := mgr.Info(t.Context(), name, InfoOptions{Offline: true})
		requireNoError(t, err, "info "+name)
		ver := ires.ActiveVersion
		if ver == "" {
			ver = ires.Version
		}
		if ires.Installed != w.installed || ires.Managed != w.managed || ires.Status != w.status || ver != w.version {
			t.Fatalf("info %s = %+v, want %+v", name, ires, w)
		}
		if name == "broken" && (!ires.Broken || len(ires.BrokenReasons) == 0) {
			t.Fatalf("info broken = %+v", ires)
		}
	}
}

func containsAny(s string, wants ...string) bool {
	for _, w := range wants {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

func TestContainedPathRejectsTraversalAndSymlinkEscape(t *testing.T) {
	e := newTestEnv(t)
	root := filepath.Join(e.parent, "version")
	outside := filepath.Join(e.parent, "outside")
	writeTestFile(t, filepath.Join(root, "safe.txt"), []byte("safe"), 0o644)
	writeTestFile(t, filepath.Join(root, "sub", "nested.txt"), []byte("nested"), 0o644)
	writeTestFile(t, filepath.Join(outside, "secret.txt"), []byte("outside-secret"), 0o644)
	requireNoError(t, os.Symlink(outside, filepath.Join(root, "escape")), "symlink dir")
	requireNoError(t, os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "link.txt")), "symlink file")
	requireNoError(t, os.Symlink(filepath.Join(root, "safe.txt"), filepath.Join(root, "inside-link.txt")), "symlink inside")

	for _, rel := range []string{
		"../outside/secret.txt",
		"sub/../../outside/secret.txt",
		"/etc/passwd",
		"",
		".",
		"..",
	} {
		data, ok, err := readRegularFileInDir(root, rel)
		if err == nil || ok || len(data) != 0 {
			t.Fatalf("readRegularFileInDir(%q) = (%q, %v, %v), want error", rel, data, ok, err)
		}
		assertExitCode(t, err, 3)
	}
	for _, rel := range []string{"escape/secret.txt", "link.txt", "inside-link.txt"} {
		data, ok, err := readRegularFileInDir(root, rel)
		if err == nil || ok || len(data) != 0 {
			t.Fatalf("readRegularFileInDir(%q) = (%q, %v, %v), want symlink error", rel, data, ok, err)
		}
		if !strings.Contains(err.Error(), "symbolic link") {
			t.Fatalf("readRegularFileInDir(%q) error = %v, want symbolic link", rel, err)
		}
		assertExitCode(t, err, 3)
	}
	if _, _, err := lstatContainedRegular(root, "escape/secret.txt"); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("lstatContainedRegular symlink dir error = %v", err)
	}
	if _, _, err := lstatContainedRegular(root, "sub"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("lstatContainedRegular dir error = %v", err)
	}

	if data, ok, err := readRegularFileInDir(root, "safe.txt"); err != nil || !ok || string(data) != "safe" {
		t.Fatalf("readRegularFileInDir(safe.txt) = (%q, %v, %v)", data, ok, err)
	}
	if data, ok, err := readRegularFileInDir(root, "sub/nested.txt"); err != nil || !ok || string(data) != "nested" {
		t.Fatalf("readRegularFileInDir(sub/nested.txt) = (%q, %v, %v)", data, ok, err)
	}
	if data, ok, err := readRegularFileInDir(root, "missing.txt"); err != nil || ok || data != nil {
		t.Fatalf("readRegularFileInDir(missing.txt) = (%q, %v, %v)", data, ok, err)
	}
	writeTestFile(t, filepath.Join(root, "big.txt"), []byte(strings.Repeat("x", maxContainedReadSize+1)), 0o644)
	if data, ok, err := readRegularFileInDir(root, "big.txt"); err == nil || ok || data != nil {
		t.Fatalf("readRegularFileInDir(big.txt) = (%d bytes, %v, %v), want size error", len(data), ok, err)
	} else if !strings.Contains(err.Error(), "exceeds size limit") {
		t.Fatalf("big.txt error = %v", err)
	} else {
		assertExitCode(t, err, 3)
	}
}

func TestViewsReadRegularFileBoundsAndSymlinks(t *testing.T) {
	dir := t.TempDir()
	valid := filepath.Join(dir, "valid.txt")
	writeTestFile(t, valid, []byte("ok"), 0o644)
	if data, ok, err := readRegularFile(valid); err != nil || !ok || string(data) != "ok" {
		t.Fatalf("readRegularFile(valid) = (%q, %v, %v)", data, ok, err)
	}
	if data, ok, err := readRegularFile(filepath.Join(dir, "missing.txt")); err != nil || ok || data != nil {
		t.Fatalf("readRegularFile(missing) = (%q, %v, %v)", data, ok, err)
	}
	big := filepath.Join(dir, "big.txt")
	writeTestFile(t, big, []byte(strings.Repeat("x", maxViewsReadSize+1)), 0o644)
	if data, ok, err := readRegularFile(big); err == nil || ok || data != nil || !strings.Contains(err.Error(), "exceeds size limit") {
		t.Fatalf("readRegularFile(big) = (%d bytes, %v, %v), want size error", len(data), ok, err)
	} else {
		assertExitCode(t, err, 5)
	}
	link := filepath.Join(dir, "link.txt")
	requireNoError(t, os.Symlink(valid, link), "create symlink")
	if data, ok, err := readRegularFile(link); err == nil || ok || data != nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("readRegularFile(symlink) = (%q, %v, %v), want symlink error", data, ok, err)
	} else {
		assertExitCode(t, err, 5)
	}
	if data, ok, err := readRegularFile(dir); err == nil || ok || data != nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("readRegularFile(dir) = (%q, %v, %v), want regular-file error", data, ok, err)
	}
}

func TestViewsManifestPathContainment(t *testing.T) {
	t.Run("traversal and absolute manifest paths", func(t *testing.T) {
		e := newTestEnv(t)
		bundle, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
		mgr := e.manager(func(o *Options) { o.CatalogURL = filepath.Join(e.parent, "missing-index.json") })
		_, err := mgr.Install(t.Context(), InstallRequest{File: bundle, NoReload: true})
		requireNoError(t, err, "install beta")

		versionDir := e.versionDir("beta", "1.0.0")
		outside := filepath.Join(e.parent, "outside")
		requireNoError(t, os.MkdirAll(outside, 0o700), "mkdir outside")
		secret := []byte("outside-secret")
		writeTestFile(t, filepath.Join(outside, "outside-LICENSE.txt"), secret, 0o644)
		writeTestFile(t, filepath.Join(outside, "secret.toml"), []byte("voice = \"OUTSIDE_SECRET\"\n"), 0o644)
		requireNoError(t, os.Remove(e.paths.EngineConfigPath("beta")), "remove engine config")
		requireNoError(t, os.Symlink(outside, filepath.Join(versionDir, "escape")), "symlink escape dir")

		mf := testManifest("beta", "1.0.0")
		mf.Files["../outside/outside-LICENSE.txt"] = ManifestFile{SHA256: sha256HexBytes(secret), Size: int64(len(secret)), Mode: "0644"}
		mf.Files["/abs-LICENSE.txt"] = ManifestFile{SHA256: sha256HexBytes(secret), Size: int64(len(secret)), Mode: "0644"}
		mf.Files["escape/outside-LICENSE.txt"] = ManifestFile{SHA256: sha256HexBytes(secret), Size: int64(len(secret)), Mode: "0644"}
		mf.EngineDefaults.ConfigTemplate = "../outside/secret.toml"
		raw, merr := json.Marshal(mf)
		requireNoError(t, merr, "marshal malicious manifest")
		writeTestFile(t, filepath.Join(versionDir, "plugin.json"), raw, 0o644)

		ires, err := mgr.Info(t.Context(), "beta", InfoOptions{Offline: true})
		requireNoError(t, err, "info malicious manifest")
		if !ires.Broken {
			t.Fatalf("malicious manifest info not broken: %+v", ires)
		}
		broken := strings.Join(ires.BrokenReasons, "\n")
		for _, rel := range []string{"../outside/outside-LICENSE.txt", "/abs-LICENSE.txt", "escape/outside-LICENSE.txt"} {
			if !strings.Contains(broken, rel) {
				t.Fatalf("broken reasons missing %q: %s", rel, broken)
			}
		}
		if !containsAny(broken, "not a local relative path", "traverses symbolic link") {
			t.Fatalf("broken reasons lack containment error: %s", broken)
		}
		for _, li := range ires.Licenses {
			if li.RelativePath == "../outside/outside-LICENSE.txt" || li.RelativePath == "/abs-LICENSE.txt" ||
				li.RelativePath == "escape/outside-LICENSE.txt" {
				if li.Present {
					t.Fatalf("unsafe license reported present: %+v", li)
				}
			}
		}
		warnings := strings.Join(ires.Warnings, "\n")
		if !strings.Contains(warnings, "secret.toml") || !strings.Contains(warnings, "not a local relative path") {
			t.Fatalf("requirements warning missing config template rejection: %s", warnings)
		}
		if strings.Contains(warnings, "OUTSIDE_SECRET") {
			t.Fatalf("warning leaked outside template content: %s", warnings)
		}

		mf.EngineDefaults.ConfigTemplate = "/etc/passwd"
		if _, _, rerr := mgr.requirementsFor(mf, versionDir, nil); rerr == nil || !strings.Contains(rerr.Error(), "not a local relative path") {
			t.Fatalf("absolute config template error = %v", rerr)
		}

		lres, err := mgr.List(t.Context(), ListOptions{Installed: true})
		requireNoError(t, err, "list malicious manifest")
		var beta *PluginSummary
		for i := range lres.Plugins {
			if lres.Plugins[i].Engine == "beta" {
				beta = &lres.Plugins[i]
			}
		}
		if beta == nil || !beta.Broken {
			t.Fatalf("malicious manifest list summary = %+v", beta)
		}
		lbroken := strings.Join(beta.BrokenReasons, "\n")
		if !strings.Contains(lbroken, "../outside/outside-LICENSE.txt") ||
			!strings.Contains(lbroken, "/abs-LICENSE.txt") ||
			!strings.Contains(lbroken, "escape/outside-LICENSE.txt") ||
			!containsAny(lbroken, "not a local relative path", "traverses symbolic link") {
			t.Fatalf("list broken reasons = %s", lbroken)
		}
	})

	t.Run("symlink license and config template outside version dir", func(t *testing.T) {
		e := newTestEnv(t)
		bundle, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
		mgr := e.manager(func(o *Options) { o.CatalogURL = filepath.Join(e.parent, "missing-index.json") })
		_, err := mgr.Install(t.Context(), InstallRequest{File: bundle, NoReload: true})
		requireNoError(t, err, "install beta")

		versionDir := e.versionDir("beta", "1.0.0")
		outside := filepath.Join(e.parent, "outside")
		requireNoError(t, os.MkdirAll(outside, 0o700), "mkdir outside")
		secretLicense := filepath.Join(outside, "outside-LICENSE.txt")
		writeTestFile(t, secretLicense, []byte("outside-license"), 0o644)
		secretTemplate := filepath.Join(outside, "secret.toml")
		writeTestFile(t, secretTemplate, []byte("voice = \"OUTSIDE_SECRET\"\n"), 0o644)
		requireNoError(t, os.Remove(filepath.Join(versionDir, "beta-LICENSE.txt")), "remove license")
		requireNoError(t, os.Symlink(secretLicense, filepath.Join(versionDir, "beta-LICENSE.txt")), "symlink license")
		requireNoError(t, os.Remove(filepath.Join(versionDir, "beta.toml")), "remove template")
		requireNoError(t, os.Symlink(secretTemplate, filepath.Join(versionDir, "beta.toml")), "symlink template")
		requireNoError(t, os.Remove(e.paths.EngineConfigPath("beta")), "remove engine config")

		ires, err := mgr.Info(t.Context(), "beta", InfoOptions{Offline: true})
		requireNoError(t, err, "info symlinked files")
		if !ires.Broken {
			t.Fatalf("symlinked files info not broken: %+v", ires)
		}
		if len(ires.Licenses) != 1 || ires.Licenses[0].RelativePath != "beta-LICENSE.txt" || ires.Licenses[0].Present {
			t.Fatalf("symlinked license = %+v", ires.Licenses)
		}
		broken := strings.Join(ires.BrokenReasons, "\n")
		if !strings.Contains(broken, "license file beta-LICENSE.txt") || !strings.Contains(broken, "symbolic link") {
			t.Fatalf("symlink broken reasons = %s", broken)
		}
		warnings := strings.Join(ires.Warnings, "\n")
		if !strings.Contains(warnings, "beta.toml") || !strings.Contains(warnings, "symbolic link") {
			t.Fatalf("symlink template warning = %s", warnings)
		}
	})
}

func TestViewsPendingJournal(t *testing.T) {
	e := newTestEnv(t)
	bundle := infoBetaBundle(t, e, "1.0.0")
	mgr := e.manager(func(o *Options) { o.CatalogURL = filepath.Join(e.parent, "missing-index.json") })
	// Crash after the ledger write leaves a pending journal with an active
	// ledger entry.
	runExpectingCrash(t, "pluginmgr.after-ledger", func() {
		_, _ = mgr.Install(t.Context(), InstallRequest{File: bundle, NoReload: true})
	})
	mustJournalPending(t, e)

	lres, err := mgr.List(t.Context(), ListOptions{Installed: true})
	requireNoError(t, err, "list pending")
	var beta *PluginSummary
	for i := range lres.Plugins {
		if lres.Plugins[i].Engine == "beta" {
			beta = &lres.Plugins[i]
		}
	}
	if beta == nil || !beta.Pending || beta.Status != LedgerStatusPending || beta.Broken {
		t.Fatalf("pending summary = %+v (all=%+v)", beta, lres.Plugins)
	}

	ires, err := mgr.Info(t.Context(), "beta", InfoOptions{Offline: true})
	requireNoError(t, err, "info pending")
	if !ires.Pending || ires.Status != LedgerStatusPending || ires.Broken {
		t.Fatalf("info pending = %+v", ires)
	}
}
