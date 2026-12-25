package pluginmgr

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type remoteCatalogWorld struct {
	e          *testEnv
	bundle     string
	catalogURL string
	tr         *phase2CountingTransport
}

// newRemoteCatalogWorld builds a generic plugin bundle and signed catalog
// served over loopback HTTP. When serveCatalog is false the serving directory
// has no catalog, so the catalog fetch returns HTTP 404.
func newRemoteCatalogWorld(t *testing.T, serveCatalog bool) *remoteCatalogWorld {
	t.Helper()
	e := newTestEnv(t)
	serveDir := t.TempDir()

	bundlePath, _ := e.bundle(bundleSpec{
		Engine: "custom", Version: "1.0.0", Sign: true,
		Template: "voice = \"en\"\n", Schema: genericSchema(), Assets: genericAssetsManifest(), Runtime: genericRuntime(),
	})
	bundleName := "bundle.tar.gz"
	bundleData, err := os.ReadFile(bundlePath)
	requireNoError(t, err, "read bundle fixture")
	writeTestFile(t, filepath.Join(serveDir, bundleName), bundleData, 0o644)

	archiveName := "voice-small-1.0.0.tar.gz"
	archivePath := filepath.Join(serveDir, archiveName)
	writeTarGzFixture(t, archivePath, []tarFixtureFile{
		{Name: "model.bin", Data: []byte("model-1.0.0"), Mode: 0o644},
		{Name: "meta.json", Data: []byte(`{"version":"1.0.0"}`), Mode: 0o644},
	})

	srv := httptest.NewServer(http.FileServer(http.Dir(serveDir)))
	t.Cleanup(srv.Close)
	base := srv.URL

	if serveCatalog {
		desc := genericAssetDescriptor(t, "voice-small", "1.0.0", archivePath, base+"/"+archiveName, func(d *CatalogAssetDescriptor) {
			d.Recommended = true
		})
		cat := buildCatalogFixture(t, catalogPluginSpec{
			Key: "custom", PublisherKey: e.pubB64, SourceRepo: "https://example.test/repo",
			Versions: map[string]string{"1.0.0": bundlePath},
			Assets:   []CatalogAssetDescriptor{desc},
		})
		cp := cat.Plugins["custom"]
		cv := cp.Versions["1.0.0"]
		cv.Assets[0].URL = base + "/" + bundleName
		cp.Versions["1.0.0"] = cv
		cat.Plugins["custom"] = cp
		_, data, sig := e.catalog(cat, true)
		writeTestFile(t, filepath.Join(serveDir, "plugin-index-v2.json"), data, 0o644)
		writeTestFile(t, filepath.Join(serveDir, "plugin-index-v2.json.sig"), sig, 0o644)
	}

	tr := &phase2CountingTransport{}
	return &remoteCatalogWorld{
		e: e, bundle: bundlePath, catalogURL: base + "/plugin-index-v2.json", tr: tr,
	}
}

func (w *remoteCatalogWorld) manager(adjust ...func(*Options)) *Manager {
	opts := []func(*Options){
		func(o *Options) {
			o.Host = genericTestHost()
			o.CatalogURL = w.catalogURL
			o.HTTPClient = &http.Client{Transport: w.tr}
		},
	}
	return w.e.manager(append(opts, adjust...)...)
}

func TestInstallRecommendedAssetsFetchesCatalogOnce(t *testing.T) {
	cases := []struct {
		name    string
		install func(t *testing.T, w *remoteCatalogWorld) (*InstallRequest, *Manager)
	}{
		{
			name: "named catalog install",
			install: func(t *testing.T, w *remoteCatalogWorld) (*InstallRequest, *Manager) {
				return &InstallRequest{Name: "custom", Version: "1.0.0", Yes: true}, w.manager()
			},
		},
		{
			name: "local bundle file install",
			install: func(t *testing.T, w *remoteCatalogWorld) (*InstallRequest, *Manager) {
				return &InstallRequest{File: w.bundle, Yes: true}, w.manager()
			},
		},
		{
			name: "local bundle explicit asset install",
			install: func(t *testing.T, w *remoteCatalogWorld) (*InstallRequest, *Manager) {
				return &InstallRequest{File: w.bundle, Assets: []string{"voice-small"}, Yes: true}, w.manager()
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newRemoteCatalogWorld(t, true)
			ireq, mgr := tc.install(t, w)
			res, err := mgr.Install(t.Context(), *ireq)
			requireNoError(t, err, "install with recommended asset")
			if !res.Changed || len(res.Assets) != 1 || res.Assets[0].Action != "install" || !res.Assets[0].Installed {
				t.Fatalf("install result = %+v", res)
			}
			if got := w.tr.count("/plugin-index-v2.json"); got != 1 {
				t.Fatalf("catalog fetches = %d, want 1", got)
			}
			if got := w.tr.count("/plugin-index-v2.json.sig"); got != 1 {
				t.Fatalf("catalog signature fetches = %d, want 1", got)
			}
			if got := w.tr.count("/voice-small-1.0.0.tar.gz"); got != 1 {
				t.Fatalf("asset archive fetches = %d, want 1", got)
			}
		})
	}
}

func TestInstallDryRunRecommendedAssetFetchesCatalogOnce(t *testing.T) {
	w := newRemoteCatalogWorld(t, true)
	mgr := w.manager()
	res, err := mgr.Install(t.Context(), InstallRequest{Name: "custom", Version: "1.0.0", DryRun: true, Yes: true})
	requireNoError(t, err, "dry-run install with recommended asset")
	if !res.DryRun || res.Plan == nil || len(res.Plan.Assets) != 1 || res.Plan.Assets[0].Action != "install" {
		t.Fatalf("dry-run result = %+v", res)
	}
	if got := w.tr.count("/plugin-index-v2.json"); got != 1 {
		t.Fatalf("dry-run catalog fetches = %d, want 1", got)
	}
}

func TestInstallRecommendedAssetCatalogUnavailableFallback(t *testing.T) {
	w := newRemoteCatalogWorld(t, false)
	mgr := w.manager()
	res, err := mgr.Install(t.Context(), InstallRequest{File: w.bundle, Yes: true})
	requireNoError(t, err, "file install with unavailable catalog")
	if !res.Changed || len(res.Assets) != 0 {
		t.Fatalf("fallback install result = %+v", res)
	}
	foundWarning := false
	for _, warn := range res.Warnings {
		if strings.Contains(warn, "catalog unavailable") && strings.Contains(warn, "installing plugin without catalog assets") {
			foundWarning = true
		}
	}
	if !foundWarning {
		t.Fatalf("warnings = %v, want catalog unavailable fallback", res.Warnings)
	}
	if got := w.tr.count("/plugin-index-v2.json"); got != 1 {
		t.Fatalf("catalog fetch attempts = %d, want 1", got)
	}
	if got := w.tr.count("/plugin-index-v2.json.sig"); got != 0 {
		t.Fatalf("catalog signature fetches = %d, want 0", got)
	}
}
