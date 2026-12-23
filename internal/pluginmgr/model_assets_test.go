package pluginmgr

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"voicego/internal/configedit"
)

func modelTestCatalogJSON(t *testing.T, models []CatalogModelAsset) []byte {
	t.Helper()
	cat := &Catalog{
		SchemaVersion: CatalogSchemaVersion,
		GeneratedAt:   "2026-12-23T00:00:00Z",
		Plugins: map[string]CatalogPlugin{
			"alpha": {
				Engine:      "alpha",
				DisplayName: "Alpha",
				Versions: map[string]CatalogVersion{
					"1.0.0": {
						PluginVersion: "1.0.0",
						MinVoicego:    "2.7.0",
						Assets: []CatalogAsset{{
							Variant: "bundled",
							OS:      "linux",
							Arch:    "amd64",
							URL:     "https://example.test/alpha-1.0.0.tar.gz",
							SHA256:  strings.Repeat("0", 64),
							Size:    10,
							Format:  "tar.gz",
						}},
						ModelAssets: models,
					},
				},
			},
		},
	}
	data, err := json.Marshal(cat)
	if err != nil {
		t.Fatalf("marshal catalog: %v", err)
	}
	return data
}

func validModelAssetFixture() CatalogModelAsset {
	archive := []byte("model-archive")
	return CatalogModelAsset{
		ID:          "voice-a",
		DisplayName: "Voice A",
		Language:    "en",
		Voice:       "amy",
		License:     "MIT",
		LicenseURL:  "https://example.test/license",
		Recommended: true,
		InstallPath: "voice-a",
		Assets: []CatalogAsset{{
			Variant: "bundled",
			OS:      "linux",
			Arch:    "amd64",
			URL:     "https://example.test/voice-a.tar.gz",
			SHA256:  sha256HexBytes(archive),
			Size:    int64(len(archive)),
			Format:  ModelAssetFormatTarGz,
		}},
	}
}

func TestCatalogModelAssetsOldCatalogCompatibility(t *testing.T) {
	data := modelTestCatalogJSON(t, nil)
	if strings.Contains(string(data), "model_assets") {
		t.Fatalf("catalog without models must omit model_assets: %s", data)
	}
	cat, err := parseCatalog(data, false)
	requireNoError(t, err, "parse catalog without model_assets")
	v := cat.Plugins["alpha"].Versions["1.0.0"]
	if v.ModelAssets != nil {
		t.Fatalf("expected nil model_assets, got %+v", v.ModelAssets)
	}
	// Raw old-format document with only the pre-model fields also parses.
	raw := []byte(`{
  "schema_version": 1,
  "generated_at": "2026-01-01T00:00:00Z",
  "plugins": {
    "alpha": {
      "engine": "alpha",
      "display_name": "Alpha",
      "versions": {
        "1.0.0": {
          "plugin_version": "1.0.0",
          "min_voicego": "2.7.0",
          "assets": [{
            "variant": "bundled", "os": "linux", "arch": "amd64",
            "url": "https://example.test/alpha.tar.gz",
            "sha256": "` + strings.Repeat("0", 64) + `", "size": 10, "format": "tar.gz"
          }]
        }
      }
    }
  }
}`)
	cat, err = parseCatalog(raw, false)
	requireNoError(t, err, "parse raw old catalog")
	if n := len(cat.Plugins["alpha"].Versions["1.0.0"].ModelAssets); n != 0 {
		t.Fatalf("expected no model assets, got %d", n)
	}
}

func TestCatalogModelAssetsValidation(t *testing.T) {
	good := func() CatalogModelAsset { return validModelAssetFixture() }
	tests := []struct {
		name      string
		edit      func(m *CatalogModelAsset) []CatalogModelAsset
		allow     bool
		wantError bool
	}{
		{name: "valid tar.gz", edit: func(m *CatalogModelAsset) []CatalogModelAsset { return []CatalogModelAsset{*m} }},
		{name: "valid tar.bz2", edit: func(m *CatalogModelAsset) []CatalogModelAsset {
			m.Assets[0].Format = ModelAssetFormatTarBz2
			m.Assets[0].URL = "https://example.test/voice-a.tar.bz2"
			return []CatalogModelAsset{*m}
		}},
		{name: "valid local file asset", allow: true, edit: func(m *CatalogModelAsset) []CatalogModelAsset {
			m.Assets[0].URL = "file:///tmp/voice-a.tar.gz"
			return []CatalogModelAsset{*m}
		}},
		{name: "valid install path default", edit: func(m *CatalogModelAsset) []CatalogModelAsset {
			m.InstallPath = ""
			return []CatalogModelAsset{*m}
		}},
		{name: "duplicate ids", edit: func(m *CatalogModelAsset) []CatalogModelAsset { return []CatalogModelAsset{*m, *m} }, wantError: true},
		{name: "empty id", edit: func(m *CatalogModelAsset) []CatalogModelAsset { m.ID = ""; return []CatalogModelAsset{*m} }, wantError: true},
		{name: "id with slash", edit: func(m *CatalogModelAsset) []CatalogModelAsset { m.ID = "a/b"; return []CatalogModelAsset{*m} }, wantError: true},
		{name: "id traversal", edit: func(m *CatalogModelAsset) []CatalogModelAsset { m.ID = "../evil"; return []CatalogModelAsset{*m} }, wantError: true},
		{name: "id dotdot", edit: func(m *CatalogModelAsset) []CatalogModelAsset { m.ID = "a..b"; return []CatalogModelAsset{*m} }, wantError: true},
		{name: "id leading dot", edit: func(m *CatalogModelAsset) []CatalogModelAsset { m.ID = ".hidden"; return []CatalogModelAsset{*m} }, wantError: true},
		{name: "id too long", edit: func(m *CatalogModelAsset) []CatalogModelAsset {
			m.ID = strings.Repeat("a", 129)
			return []CatalogModelAsset{*m}
		}, wantError: true},
		{name: "install_path slash", edit: func(m *CatalogModelAsset) []CatalogModelAsset {
			m.InstallPath = "voices/a"
			return []CatalogModelAsset{*m}
		}, wantError: true},
		{name: "install_path traversal", edit: func(m *CatalogModelAsset) []CatalogModelAsset {
			m.InstallPath = "../outside"
			return []CatalogModelAsset{*m}
		}, wantError: true},
		{name: "install_path dot", edit: func(m *CatalogModelAsset) []CatalogModelAsset {
			m.InstallPath = "."
			return []CatalogModelAsset{*m}
		}, wantError: true},
		{name: "license_url insecure http", edit: func(m *CatalogModelAsset) []CatalogModelAsset {
			m.LicenseURL = "http://example.test/license"
			return []CatalogModelAsset{*m}
		}, wantError: true},
		{name: "license_url file", edit: func(m *CatalogModelAsset) []CatalogModelAsset {
			m.LicenseURL = "file:///etc/passwd"
			return []CatalogModelAsset{*m}
		}, wantError: true},
		{name: "license_url invalid", edit: func(m *CatalogModelAsset) []CatalogModelAsset {
			m.LicenseURL = "://bad"
			return []CatalogModelAsset{*m}
		}, wantError: true},
		{name: "no assets", edit: func(m *CatalogModelAsset) []CatalogModelAsset {
			m.Assets = nil
			return []CatalogModelAsset{*m}
		}, wantError: true},
		{name: "missing variant", edit: func(m *CatalogModelAsset) []CatalogModelAsset {
			m.Assets[0].Variant = ""
			return []CatalogModelAsset{*m}
		}, wantError: true},
		{name: "missing os", edit: func(m *CatalogModelAsset) []CatalogModelAsset {
			m.Assets[0].OS = ""
			return []CatalogModelAsset{*m}
		}, wantError: true},
		{name: "missing arch", edit: func(m *CatalogModelAsset) []CatalogModelAsset {
			m.Assets[0].Arch = ""
			return []CatalogModelAsset{*m}
		}, wantError: true},
		{name: "duplicate variant", edit: func(m *CatalogModelAsset) []CatalogModelAsset {
			dup := m.Assets[0]
			dup.URL = "https://example.test/voice-a-2.tar.gz"
			m.Assets = append(m.Assets, dup)
			return []CatalogModelAsset{*m}
		}, wantError: true},
		{name: "format xz", edit: func(m *CatalogModelAsset) []CatalogModelAsset {
			m.Assets[0].Format = "tar.xz"
			m.Assets[0].URL = "https://example.test/voice-a.tar.xz"
			return []CatalogModelAsset{*m}
		}, wantError: true},
		{name: "format zip", edit: func(m *CatalogModelAsset) []CatalogModelAsset {
			m.Assets[0].Format = "zip"
			m.Assets[0].URL = "https://example.test/voice-a.zip"
			return []CatalogModelAsset{*m}
		}, wantError: true},
		{name: "url suffix mismatch", edit: func(m *CatalogModelAsset) []CatalogModelAsset {
			m.Assets[0].URL = "https://example.test/voice-a.tar.bz2"
			return []CatalogModelAsset{*m}
		}, wantError: true},
		{name: "url insecure non-loopback http", edit: func(m *CatalogModelAsset) []CatalogModelAsset {
			m.Assets[0].URL = "http://example.test/voice-a.tar.gz"
			return []CatalogModelAsset{*m}
		}, wantError: true},
		{name: "url file not allowed", edit: func(m *CatalogModelAsset) []CatalogModelAsset {
			m.Assets[0].URL = "file:///tmp/voice-a.tar.gz"
			return []CatalogModelAsset{*m}
		}, wantError: true},
		{name: "url unsupported scheme", edit: func(m *CatalogModelAsset) []CatalogModelAsset {
			m.Assets[0].URL = "ftp://example.test/voice-a.tar.gz"
			return []CatalogModelAsset{*m}
		}, wantError: true},
		{name: "sha uppercase", edit: func(m *CatalogModelAsset) []CatalogModelAsset {
			m.Assets[0].SHA256 = strings.ToUpper(m.Assets[0].SHA256)
			return []CatalogModelAsset{*m}
		}, wantError: true},
		{name: "sha short", edit: func(m *CatalogModelAsset) []CatalogModelAsset {
			m.Assets[0].SHA256 = strings.Repeat("a", 63)
			return []CatalogModelAsset{*m}
		}, wantError: true},
		{name: "sha non hex", edit: func(m *CatalogModelAsset) []CatalogModelAsset {
			m.Assets[0].SHA256 = strings.Repeat("g", 64)
			return []CatalogModelAsset{*m}
		}, wantError: true},
		{name: "size zero", edit: func(m *CatalogModelAsset) []CatalogModelAsset {
			m.Assets[0].Size = 0
			return []CatalogModelAsset{*m}
		}, wantError: true},
		{name: "size negative", edit: func(m *CatalogModelAsset) []CatalogModelAsset {
			m.Assets[0].Size = -1
			return []CatalogModelAsset{*m}
		}, wantError: true},
		{name: "size over max", edit: func(m *CatalogModelAsset) []CatalogModelAsset {
			m.Assets[0].Size = MaxModelArchiveSize + 1
			return []CatalogModelAsset{*m}
		}, wantError: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := good()
			models := tc.edit(&m)
			data := modelTestCatalogJSON(t, models)
			_, err := parseCatalog(data, tc.allow)
			if tc.wantError {
				assertExitCode(t, err, configedit.ExitValidation)
				return
			}
			requireNoError(t, err, "parse valid model assets")
		})
	}
}

func TestCatalogModelAssetHelpersAndSelection(t *testing.T) {
	m := validModelAssetFixture()
	m.InstallPath = ""
	if got := m.EffectiveInstallPath(); got != m.ID {
		t.Fatalf("EffectiveInstallPath default = %q, want %q", got, m.ID)
	}
	m.InstallPath = "custom-dir"
	if got := m.EffectiveInstallPath(); got != "custom-dir" {
		t.Fatalf("EffectiveInstallPath = %q", got)
	}

	assets := []CatalogAsset{
		{Variant: "other", OS: "linux", Arch: "amd64", URL: "https://example.test/o.tar.gz", Format: "tar.gz"},
		{Variant: "native", OS: "linux", Arch: "amd64", URL: "https://example.test/n.tar.bz2", Format: "tar.bz2"},
		{Variant: "distro", OS: "linux", Arch: "amd64", URL: "https://example.test/d.tar.gz", Format: "tar.gz"},
		{Variant: "bundled", OS: "linux", Arch: "amd64", URL: "https://example.test/b.tar.gz", Format: "tar.gz"},
		{Variant: "bundled", OS: "darwin", Arch: "arm64", URL: "https://example.test/mac.tar.gz", Format: "tar.gz"},
	}
	model := CatalogModelAsset{ID: "voice", Assets: assets}
	selectionCases := []struct {
		name   string
		assets []CatalogAsset
		want   string
	}{
		{name: "all prefer bundled", assets: assets, want: "bundled"},
		{name: "without bundled prefer distro", assets: assets[:3], want: "distro"},
		{name: "without bundled or distro prefer native", assets: assets[:2], want: "native"},
		{name: "only other", assets: assets[:1], want: "other"},
	}
	for _, sc := range selectionCases {
		m := CatalogModelAsset{ID: "voice", Assets: sc.assets}
		got, warns, err := SelectModelAsset(&m, "linux", "amd64", "")
		requireNoError(t, err, "select model asset "+sc.name)
		if got == nil || got.Variant != sc.want {
			t.Fatalf("%s: selection = %+v, want variant %q", sc.name, got, sc.want)
		}
		if len(warns) != 0 {
			t.Fatalf("%s: unexpected warnings: %v", sc.name, warns)
		}
	}
	got, _, err := SelectModelAsset(&model, "linux", "amd64", "native")
	requireNoError(t, err, "override variant")
	if got == nil || got.Variant != "native" {
		t.Fatalf("override selection = %+v", got)
	}
	_, _, err = SelectModelAsset(&model, "linux", "amd64", "missing")
	assertExitCode(t, err, configedit.ExitRuntime)
	_, _, err = SelectModelAsset(&model, "plan9", "mips", "")
	assertExitCode(t, err, configedit.ExitRuntime)
	_, _, err = SelectModelAsset(nil, "linux", "amd64", "")
	assertExitCode(t, err, configedit.ExitRuntime)

	// An unsupported format is skipped with a warning rather than selected.
	skipModel := CatalogModelAsset{ID: "voice", Assets: []CatalogAsset{
		{Variant: "bundled", OS: "linux", Arch: "amd64", URL: "https://example.test/b.zip", Format: "zip"},
		{Variant: "distro", OS: "linux", Arch: "amd64", URL: "https://example.test/d.tar.gz", Format: "tar.gz"},
	}}
	got, warnings, err := SelectModelAsset(&skipModel, "linux", "amd64", "")
	requireNoError(t, err, "select with skipped bundle")
	if got == nil || got.Variant != "distro" || len(warnings) != 1 || !strings.Contains(warnings[0], "unsupported") {
		t.Fatalf("selection = %+v warnings=%v", got, warnings)
	}

	v := &CatalogVersion{ModelAssets: []CatalogModelAsset{
		{ID: "one", Recommended: true},
		{ID: "two"},
		{ID: "three", Recommended: true},
	}}
	byID, ok := v.ModelAssetByID("two")
	if !ok || byID.ID != "two" {
		t.Fatalf("ModelAssetByID(two) = %+v, %v", byID, ok)
	}
	if _, ok := v.ModelAssetByID("missing"); ok {
		t.Fatal("unexpected model id lookup hit")
	}
	rec := v.RecommendedModelAssets()
	if len(rec) != 2 || rec[0].ID != "one" || rec[1].ID != "three" {
		t.Fatalf("RecommendedModelAssets = %+v", rec)
	}
}

func signedModelCatalogResult(t *testing.T, e *testEnv, models []CatalogModelAsset) *IndexResult {
	t.Helper()
	bundlePath := filepath.Join(t.TempDir(), "alpha-bundle.tar.gz")
	writeTestFile(t, bundlePath, []byte("bundle-bytes"), 0o644)
	cat := buildCatalogFixture(t, catalogPluginSpec{
		Key:          "alpha",
		PublisherKey: e.pubB64,
		SourceRepo:   "https://example.test/repo",
		Versions:     map[string]string{"1.0.0": bundlePath},
	})
	p := cat.Plugins["alpha"]
	v := p.Versions["1.0.0"]
	v.ModelAssets = models
	p.Versions["1.0.0"] = v
	cat.Plugins["alpha"] = p
	idxPath, _, _ := e.catalog(cat, true)
	cacheDir := t.TempDir()
	res, err := LoadIndex(context.Background(), IndexOptions{
		URL: idxPath, TrustKeyPath: e.trustKeyPath, CacheDir: cacheDir, Getenv: os.Getenv,
	})
	requireNoError(t, err, "load signed model catalog")
	// Re-load offline from the verified cache to exercise both verified paths.
	offline, err := LoadIndex(context.Background(), IndexOptions{
		URL: idxPath, TrustKeyPath: e.trustKeyPath, CacheDir: cacheDir, Offline: true, Getenv: os.Getenv,
	})
	requireNoError(t, err, "load signed model catalog offline")
	if !offline.FromCache {
		t.Fatal("expected offline catalog from cache")
	}
	if _, err := offline.ModelTrust(); err != nil {
		t.Fatalf("offline ModelTrust: %v", err)
	}
	return res
}

func TestModelTrustGate(t *testing.T) {
	e := newTestEnv(t)
	res := signedModelCatalogResult(t, e, []CatalogModelAsset{validModelAssetFixture()})
	trust, err := res.ModelTrust()
	requireNoError(t, err, "ModelTrust signed catalog")
	if !trust.Valid() || trust.KeyID() != e.keyID {
		t.Fatalf("trust = %+v", trust)
	}
	if got, want := trust.CatalogSHA256(), sha256HexBytes(res.Bytes); got != want {
		t.Fatalf("CatalogSHA256 = %q, want %q", got, want)
	}
	if (ModelTrust{}).Valid() || (ModelTrust{}).CatalogSHA256() != "" {
		t.Fatal("zero ModelTrust must be invalid")
	}

	// Unsigned catalogs (--allow-unsigned) must never yield a model trust
	// proof, even though the catalog itself is usable for plugin installs.
	cat := buildCatalogFixture(t, catalogPluginSpec{
		Key:          "alpha",
		PublisherKey: e.pubB64,
		SourceRepo:   "https://example.test/repo",
		Versions:     map[string]string{"1.0.0": writeTempBundleFile(t)},
	})
	idxPath, _, _ := e.catalog(cat, false)
	unsignedRes, err := LoadIndex(context.Background(), IndexOptions{
		URL: idxPath, CacheDir: t.TempDir(), AllowUnsigned: true, Getenv: os.Getenv,
	})
	requireNoError(t, err, "load unsigned catalog")
	if !unsignedRes.Unsigned {
		t.Fatal("expected unsigned result")
	}
	_, err = unsignedRes.ModelTrust()
	assertExitCode(t, err, configedit.ExitUsage)
	if err == nil || !strings.Contains(err.Error(), "unsigned catalog") {
		t.Fatalf("unsigned refusal message: %v", err)
	}

	// Fabricating an IndexResult outside this package cannot set verified.
	fabricated := &IndexResult{
		Catalog:     cat,
		Bytes:       []byte("{}"),
		SignedKeyID: e.keyID,
	}
	_, err = fabricated.ModelTrust()
	assertExitCode(t, err, configedit.ExitUsage)
	_, err = (*IndexResult)(nil).ModelTrust()
	assertExitCode(t, err, configedit.ExitUsage)

	// Download refuses zero/forged trust with exit 2 before touching disk.
	archive := makeModelTarGz(t, validBundleEntries())
	model := modelForLocalArchive(t, archive)
	cacheDir := filepath.Join(t.TempDir(), "cache")
	_, err = DownloadModelAsset(context.Background(), model, model.Assets[0], ModelTrust{}, ModelDownloadOptions{Dir: cacheDir})
	assertExitCode(t, err, configedit.ExitUsage)
	if pathExists(cacheDir) {
		t.Fatal("refused download must not create the cache directory")
	}
	_, err = DownloadModelAsset(context.Background(), model, model.Assets[0], fabricatedTrustForTest(), ModelDownloadOptions{Dir: cacheDir})
	assertExitCode(t, err, configedit.ExitUsage)
}

func writeTempBundleFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "bundle.tar.gz")
	writeTestFile(t, p, []byte("bundle"), 0o644)
	return p
}

// fabricatedTrustForTest produces a non-zero ModelTrust without a verified
// catalog, to prove DownloadModelAsset does not rely on a caller-supplied flag.
func fabricatedTrustForTest() ModelTrust {
	return ModelTrust{verified: false, keyID: "forged"}
}

func modelForLocalArchive(t *testing.T, archive []byte) CatalogModelAsset {
	t.Helper()
	p := filepath.Join(t.TempDir(), "voice.tar.gz")
	writeTestFile(t, p, archive, 0o644)
	return CatalogModelAsset{
		ID:          "voice",
		InstallPath: "voice",
		Assets: []CatalogAsset{{
			Variant: "bundled",
			OS:      runtime.GOOS,
			Arch:    runtime.GOARCH,
			URL:     "file://" + p,
			SHA256:  sha256HexBytes(archive),
			Size:    int64(len(archive)),
			Format:  ModelAssetFormatTarGz,
		}},
	}
}

func TestDownloadModelAssetLocalCacheAndOffline(t *testing.T) {
	e := newTestEnv(t)
	archive := makeModelTarGz(t, validBundleEntries())
	model := modelForLocalArchive(t, archive)
	res := signedModelCatalogResult(t, e, []CatalogModelAsset{model})
	trust, err := res.ModelTrust()
	requireNoError(t, err, "ModelTrust")
	selected, _, err := SelectModelAsset(&model, runtime.GOOS, runtime.GOARCH, "")
	requireNoError(t, err, "select model asset")

	// Empty Dir resolves $XDG_CACHE_HOME/voicego/downloads via Getenv.
	got, err := DownloadModelAsset(context.Background(), model, *selected, trust, ModelDownloadOptions{Getenv: os.Getenv})
	requireNoError(t, err, "download to default cache")
	wantPath := filepath.Join(e.paths.DownloadsDir(), sha256HexBytes(archive))
	if got.Path != wantPath || got.FromCache || got.SHA256 != sha256HexBytes(archive) || got.Size != int64(len(archive)) {
		t.Fatalf("first download result = %+v, want path %s", got, wantPath)
	}
	if fi, err := os.Stat(wantPath); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("cached archive stat: %v %v", fi, err)
	}
	if fi, err := os.Stat(e.paths.DownloadsDir()); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("cache dir stat: %v %v", fi, err)
	}
	cached, err := os.ReadFile(wantPath)
	requireNoError(t, err, "read cached archive")
	if string(cached) != string(archive) {
		t.Fatal("cached archive bytes differ")
	}

	// Reuse re-hashes the cache entry and reports FromCache.
	got, err = DownloadModelAsset(context.Background(), model, *selected, trust, ModelDownloadOptions{Getenv: os.Getenv})
	requireNoError(t, err, "cache hit")
	if !got.FromCache || got.Path != wantPath {
		t.Fatalf("cache hit result = %+v", got)
	}
	// Offline reuse of the verified cache entry succeeds.
	got, err = DownloadModelAsset(context.Background(), model, *selected, trust, ModelDownloadOptions{Getenv: os.Getenv, Offline: true})
	requireNoError(t, err, "offline cache hit")
	if !got.FromCache || got.Path != wantPath {
		t.Fatalf("offline cache hit result = %+v", got)
	}
	// Offline with an empty cache is an operational error, not a refusal.
	emptyDir := filepath.Join(t.TempDir(), "empty")
	_, err = DownloadModelAsset(context.Background(), model, *selected, trust, ModelDownloadOptions{Dir: emptyDir, Offline: true})
	assertExitCode(t, err, configedit.ExitOperational)
	if pathExists(filepath.Join(emptyDir, sha256HexBytes(archive))) {
		t.Fatal("offline miss must not create a cache entry")
	}

	// An artifact not present in the model entry is rejected.
	other := *selected
	other.Size++
	_, err = DownloadModelAsset(context.Background(), model, other, trust, ModelDownloadOptions{Dir: emptyDir})
	assertExitCode(t, err, configedit.ExitValidation)
}

func TestDownloadModelAssetTamperedCatalogAndPoisonedCache(t *testing.T) {
	e := newTestEnv(t)
	archive := makeModelTarGz(t, validBundleEntries())
	goodModel := modelForLocalArchive(t, archive)

	t.Run("catalog hash mismatch", func(t *testing.T) {
		bad := goodModel
		bad.Assets = append([]CatalogAsset(nil), goodModel.Assets...)
		bad.Assets[0].SHA256 = strings.Repeat("a", 64)
		res := signedModelCatalogResult(t, e, []CatalogModelAsset{bad})
		trust, err := res.ModelTrust()
		requireNoError(t, err, "trust")
		dir := filepath.Join(t.TempDir(), "cache")
		_, err = DownloadModelAsset(context.Background(), bad, bad.Assets[0], trust, ModelDownloadOptions{Dir: dir})
		assertExitCode(t, err, configedit.ExitValidation)
		assertEmptyDir(t, dir)
	})

	t.Run("catalog size mismatch larger", func(t *testing.T) {
		bad := goodModel
		bad.Assets = append([]CatalogAsset(nil), goodModel.Assets...)
		bad.Assets[0].Size += 5
		res := signedModelCatalogResult(t, e, []CatalogModelAsset{bad})
		trust, err := res.ModelTrust()
		requireNoError(t, err, "trust")
		dir := filepath.Join(t.TempDir(), "cache")
		_, err = DownloadModelAsset(context.Background(), bad, bad.Assets[0], trust, ModelDownloadOptions{Dir: dir})
		assertExitCode(t, err, configedit.ExitValidation)
		assertEmptyDir(t, dir)
	})

	t.Run("catalog size mismatch smaller", func(t *testing.T) {
		bad := goodModel
		bad.Assets = append([]CatalogAsset(nil), goodModel.Assets...)
		bad.Assets[0].Size -= 5
		res := signedModelCatalogResult(t, e, []CatalogModelAsset{bad})
		trust, err := res.ModelTrust()
		requireNoError(t, err, "trust")
		dir := filepath.Join(t.TempDir(), "cache")
		_, err = DownloadModelAsset(context.Background(), bad, bad.Assets[0], trust, ModelDownloadOptions{Dir: dir})
		assertExitCode(t, err, configedit.ExitValidation)
		assertEmptyDir(t, dir)
	})

	res := signedModelCatalogResult(t, e, []CatalogModelAsset{goodModel})
	trust, err := res.ModelTrust()
	requireNoError(t, err, "trust")
	sha := sha256HexBytes(archive)
	setups := []struct {
		name  string
		setup func(t *testing.T, dir string)
	}{
		{name: "wrong bytes same size", setup: func(t *testing.T, dir string) {
			bad := append([]byte(nil), archive...)
			bad[len(bad)-1] ^= 0xff
			writeTestFile(t, filepath.Join(dir, sha), bad, 0o600)
		}},
		{name: "wrong size", setup: func(t *testing.T, dir string) {
			writeTestFile(t, filepath.Join(dir, sha), append(append([]byte(nil), archive...), 'x'), 0o600)
		}},
		{name: "symlink", setup: func(t *testing.T, dir string) {
			target := filepath.Join(t.TempDir(), "real")
			writeTestFile(t, target, archive, 0o600)
			if err := os.Symlink(target, filepath.Join(dir, sha)); err != nil {
				t.Fatalf("symlink: %v", err)
			}
		}},
		{name: "directory", setup: func(t *testing.T, dir string) {
			if err := os.MkdirAll(filepath.Join(dir, sha), 0o700); err != nil {
				t.Fatalf("mkdir poisoned entry: %v", err)
			}
		}},
	}
	for _, tc := range setups {
		t.Run("poisoned "+tc.name, func(t *testing.T) {
			for _, offline := range []bool{false, true} {
				dir := filepath.Join(t.TempDir(), "cache")
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatalf("mkdir cache: %v", err)
				}
				tc.setup(t, dir)
				_, err := DownloadModelAsset(context.Background(), goodModel, goodModel.Assets[0], trust, ModelDownloadOptions{Dir: dir, Offline: offline})
				assertExitCode(t, err, configedit.ExitValidation)
				entries, rerr := os.ReadDir(dir)
				if rerr != nil {
					t.Fatalf("read cache dir: %v", rerr)
				}
				for _, ent := range entries {
					if strings.HasSuffix(ent.Name(), ".part") {
						t.Fatalf("leftover partial file %s", ent.Name())
					}
				}
			}
		})
	}
}

func assertEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		t.Fatalf("read dir %s: %v", dir, err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("expected empty dir %s, found %v", dir, names)
	}
}

func TestDownloadModelAssetHTTP(t *testing.T) {
	e := newTestEnv(t)
	archive := makeModelTarGz(t, validBundleEntries())
	sha := sha256HexBytes(archive)

	type requestLog struct {
		mu      sync.Mutex
		count   int
		rangeHd string
		ua      string
	}
	tests := []struct {
		name      string
		handler   func(w http.ResponseWriter, r *http.Request)
		wantErr   int
		wantCache bool
	}{
		{
			name: "success",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(archive)
			},
			wantCache: true,
		},
		{
			name: "chunked oversized body",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				_, _ = w.Write(append(append([]byte(nil), archive...), []byte("extra")...))
			},
			wantErr: configedit.ExitValidation,
		},
		{
			name: "short body",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				_, _ = w.Write(archive[:len(archive)-3])
			},
			wantErr: configedit.ExitValidation,
		},
		{
			name: "same size wrong hash",
			handler: func(w http.ResponseWriter, r *http.Request) {
				bad := append([]byte(nil), archive...)
				bad[len(bad)/2] ^= 0xff
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(bad)
			},
			wantErr: configedit.ExitValidation,
		},
		{
			name: "http 404",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "missing", http.StatusNotFound)
			},
			wantErr: configedit.ExitOperational,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var log requestLog
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				log.mu.Lock()
				log.count++
				log.rangeHd = r.Header.Get("Range")
				log.ua = r.Header.Get("User-Agent")
				log.mu.Unlock()
				if r.URL.Path != "/voice.tar.gz" {
					http.NotFound(w, r)
					return
				}
				tc.handler(w, r)
			}))
			defer srv.Close()

			model := CatalogModelAsset{
				ID: "voice",
				Assets: []CatalogAsset{{
					Variant: "bundled",
					OS:      runtime.GOOS,
					Arch:    runtime.GOARCH,
					URL:     srv.URL + "/voice.tar.gz",
					SHA256:  sha,
					Size:    int64(len(archive)),
					Format:  ModelAssetFormatTarGz,
				}},
			}
			res := signedModelCatalogResult(t, e, []CatalogModelAsset{model})
			trust, err := res.ModelTrust()
			requireNoError(t, err, "trust")
			dir := filepath.Join(t.TempDir(), "cache")
			got, err := DownloadModelAsset(context.Background(), model, model.Assets[0], trust, ModelDownloadOptions{
				Dir: dir, HTTPClient: srv.Client(),
			})
			log.mu.Lock()
			count, rangeHd, ua := log.count, log.rangeHd, log.ua
			log.mu.Unlock()
			if count != 1 || rangeHd != "" || ua != "voicego" {
				t.Fatalf("request log: count=%d range=%q ua=%q", count, rangeHd, ua)
			}
			if tc.wantErr != 0 {
				assertExitCode(t, err, tc.wantErr)
				assertEmptyDir(t, dir)
				return
			}
			requireNoError(t, err, "download over HTTP")
			if !tc.wantCache || got.FromCache || got.Path != filepath.Join(dir, sha) {
				t.Fatalf("result = %+v", got)
			}
			data, rerr := os.ReadFile(got.Path)
			requireNoError(t, rerr, "read downloaded archive")
			if string(data) != string(archive) {
				t.Fatal("downloaded bytes differ")
			}
		})
	}
}
