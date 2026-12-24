package pluginmgr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"voicego/internal/configedit"
)

func TestLoadIndexDefaultSourceRequiresTrust(t *testing.T) {
	e := newTestEnv(t)
	e.trustKeyPath = ""
	opts := IndexOptions{
		Getenv:     os.Getenv,
		CacheDir:   t.TempDir(),
		HTTPClient: http.DefaultClient,
	}
	_, err := LoadIndex(context.Background(), opts)
	assertExitCode(t, err, configedit.ExitUsage)
	// --allow-unsigned lets the default source proceed as unsigned; the
	// network is irrelevant because we give a custom source below.
	bundle, _ := e.bundle(bundleSpec{Engine: "alpha", Version: "1.0.0", Sign: true})
	cat := e.simpleCatalog("alpha", "1.0.0", bundle)
	idxPath, _, _ := e.catalog(cat, false)
	opts.URL = idxPath
	_, err = LoadIndex(context.Background(), opts)
	assertExitCode(t, err, configedit.ExitUsage)
	opts.AllowUnsigned = true
	res, err := LoadIndex(context.Background(), opts)
	requireNoError(t, err, "unsigned custom catalog")
	if !res.Unsigned || res.SignedKeyID != "" {
		t.Fatalf("expected unsigned result: %+v", res)
	}
	if len(res.Warnings) == 0 || !strings.Contains(res.Warnings[0], "unsigned") {
		t.Fatalf("missing unsigned warning: %v", res.Warnings)
	}
}

func TestLoadIndexSignedFileSourceAndCache(t *testing.T) {
	e := newTestEnv(t)
	bundle, _ := e.bundle(bundleSpec{Engine: "alpha", Version: "1.0.0", Sign: true})
	cat := e.simpleCatalog("alpha", "1.0.0", bundle)
	idxPath, data, _ := e.catalog(cat, true)
	cacheDir := t.TempDir()
	opts := IndexOptions{
		URL: idxPath, TrustKeyPath: e.trustKeyPath, CacheDir: cacheDir, Getenv: os.Getenv,
	}
	res, err := LoadIndex(context.Background(), opts)
	requireNoError(t, err, "load signed local catalog")
	if res.SignedKeyID != e.keyID || res.Unsigned || res.FromCache {
		t.Fatalf("unexpected provenance: %+v", res)
	}
	if string(res.Bytes) != string(data) {
		t.Fatal("catalog bytes mismatch")
	}
	if _, ok := res.Catalog.Plugins["alpha"]; !ok {
		t.Fatal("alpha plugin missing from catalog")
	}
	// Cache files must be private and re-verifiable.
	cachePath := filepath.Join(cacheDir, "plugin-index-v2.json")
	if fi, err := os.Stat(cachePath); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("cache file mode: %v %v", fi, err)
	}
	if fi, err := os.Stat(filepath.Join(cacheDir, "plugin-index-v2.json.sig")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("cache sig mode: %v %v", fi, err)
	}
	if fi, err := os.Stat(cacheDir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("cache dir mode: %v %v", fi, err)
	}
	// Offline loads the verified cache.
	res, err = LoadIndex(context.Background(), IndexOptions{
		URL: idxPath, TrustKeyPath: e.trustKeyPath, CacheDir: cacheDir, Offline: true, Getenv: os.Getenv,
	})
	requireNoError(t, err, "offline cached catalog")
	if !res.FromCache || res.SignedKeyID != e.keyID {
		t.Fatalf("offline result: %+v", res)
	}
	if len(res.Warnings) == 0 || !strings.Contains(res.Warnings[0], "offline") {
		t.Fatalf("offline warning missing: %v", res.Warnings)
	}
	// Tamper with cached catalog: offline must reject.
	writeTestFile(t, cachePath, append(append([]byte(nil), data...), '\n'), 0o600)
	_, err = LoadIndex(context.Background(), IndexOptions{
		URL: idxPath, TrustKeyPath: e.trustKeyPath, CacheDir: cacheDir, Offline: true, Getenv: os.Getenv,
	})
	assertExitCode(t, err, configedit.ExitValidation)
}

func TestLoadIndexOfflineMissingCache(t *testing.T) {
	e := newTestEnv(t)
	_, err := LoadIndex(context.Background(), IndexOptions{
		URL: "/nonexistent/plugin-index-v2.json", TrustKeyPath: e.trustKeyPath,
		CacheDir: t.TempDir(), Offline: true, Getenv: os.Getenv,
	})
	assertExitCode(t, err, configedit.ExitOperational)
}

func TestLoadIndexTamperedSignatureAndCatalog(t *testing.T) {
	e := newTestEnv(t)
	bundle, _ := e.bundle(bundleSpec{Engine: "alpha", Version: "1.0.0", Sign: true})
	cat := e.simpleCatalog("alpha", "1.0.0", bundle)
	idxPath, data, sig := e.catalog(cat, true)
	// Tampered catalog bytes with original signature.
	writeTestFile(t, idxPath, append(append([]byte(nil), data...), ' '), 0o644)
	_, err := LoadIndex(context.Background(), IndexOptions{
		URL: idxPath, TrustKeyPath: e.trustKeyPath, CacheDir: t.TempDir(), Getenv: os.Getenv,
	})
	assertExitCode(t, err, configedit.ExitValidation)
	// Restore catalog bytes but replace sig with a signature from another key.
	writeTestFile(t, idxPath, data, 0o644)
	_, priv2, _, _ := newTestKey(t)
	writeTestFile(t, idxPath+".sig", Sign(IndexSignatureDomain, data, "other", priv2), 0o644)
	_, err = LoadIndex(context.Background(), IndexOptions{
		URL: idxPath, TrustKeyPath: e.trustKeyPath, CacheDir: t.TempDir(), Getenv: os.Getenv,
	})
	assertExitCode(t, err, configedit.ExitValidation)
	// Unknown key id in envelope against trust file.
	writeTestFile(t, idxPath+".sig", Sign(IndexSignatureDomain, data, "unknown", e.priv), 0o644)
	_, err = LoadIndex(context.Background(), IndexOptions{
		URL: idxPath, TrustKeyPath: e.trustKeyPath, CacheDir: t.TempDir(), Getenv: os.Getenv,
	})
	assertExitCode(t, err, configedit.ExitValidation)
	// Bad signature must fail even with --allow-unsigned.
	_, err = LoadIndex(context.Background(), IndexOptions{
		URL: idxPath, TrustKeyPath: e.trustKeyPath, CacheDir: t.TempDir(), AllowUnsigned: true, Getenv: os.Getenv,
	})
	assertExitCode(t, err, configedit.ExitValidation)
	// Unsigned catalog without --allow-unsigned.
	writeTestFile(t, idxPath+".sig", sig, 0o644)
	_ = os.Remove(idxPath + ".sig")
	_, err = LoadIndex(context.Background(), IndexOptions{
		URL: idxPath, TrustKeyPath: e.trustKeyPath, CacheDir: t.TempDir(), Getenv: os.Getenv,
	})
	assertExitCode(t, err, configedit.ExitValidation)
}

func TestLoadIndexCustomSourceTrustViaEnv(t *testing.T) {
	e := newTestEnv(t)
	bundle, _ := e.bundle(bundleSpec{Engine: "alpha", Version: "1.0.0", Sign: true})
	cat := e.simpleCatalog("alpha", "1.0.0", bundle)
	idxPath, _, _ := e.catalog(cat, true)
	t.Setenv("VOICEGO_PLUGIN_INDEX", idxPath)
	t.Setenv("VOICEGO_PLUGIN_TRUST_KEYS", e.trustKeyPath)
	res, err := LoadIndex(context.Background(), IndexOptions{
		CacheDir: t.TempDir(), Getenv: os.Getenv,
	})
	requireNoError(t, err, "env source")
	if res.Source != idxPath || res.SignedKeyID != e.keyID {
		t.Fatalf("env source result: %+v", res)
	}
	// Default source URL plus explicit trust key override.
	res, err = LoadIndex(context.Background(), IndexOptions{
		URL: DefaultCatalogURL, TrustKeyPath: e.trustKeyPath, CacheDir: t.TempDir(), Offline: true, Getenv: os.Getenv,
	})
	// Offline without cache falls back to operational (trust ring is valid).
	assertExitCode(t, err, configedit.ExitOperational)
	_ = res
	// Custom source never uses embedded keys; ensure env index key works.
	t.Setenv("VOICEGO_PLUGIN_TRUST_KEYS", "")
	t.Setenv("VOICEGO_PLUGIN_INDEX_KEY", e.pubB64)
	res, err = LoadIndex(context.Background(), IndexOptions{
		CacheDir: t.TempDir(), Getenv: os.Getenv,
	})
	requireNoError(t, err, "env index key")
	if res.SignedKeyID == "" {
		t.Fatal("expected signed key id with wildcard index key")
	}
}

func TestLoadIndexHTTPLoopbackAndFallback(t *testing.T) {
	e := newTestEnv(t)
	bundle, _ := e.bundle(bundleSpec{Engine: "alpha", Version: "1.0.0", Sign: true})
	cat := useRemoteCatalogAssets(e.simpleCatalog("alpha", "1.0.0", bundle))
	_, data, sig := e.catalog(cat, true)
	var fail atomic.Bool
	var redirects atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/plugin-index-v2.json":
			if fail.Load() {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			_, _ = w.Write(data)
		case "/plugin-index-v2.json.sig":
			_, _ = w.Write(sig)
		case "/loop":
			redirects.Add(1)
			http.Redirect(w, r, "/loop", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	cacheDir := t.TempDir()
	base := IndexOptions{
		URL: srv.URL + "/plugin-index-v2.json", TrustKeyPath: e.trustKeyPath,
		CacheDir: cacheDir, Getenv: os.Getenv,
	}
	res, err := LoadIndex(context.Background(), base)
	requireNoError(t, err, "http catalog")
	if res.SignedKeyID != e.keyID || res.FromCache {
		t.Fatalf("http result: %+v", res)
	}
	// Server failure falls back to verified cache with warning.
	fail.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err = LoadIndex(ctx, base)
	requireNoError(t, err, "catalog cache fallback")
	if !res.FromCache || len(res.Warnings) == 0 || !strings.Contains(res.Warnings[0], "using cached catalog") {
		t.Fatalf("fallback result: %+v", res)
	}
	// Without cache, HTTP failure is operational (exit 1).
	base.CacheDir = t.TempDir()
	_, err = LoadIndex(ctx, base)
	assertExitCode(t, err, configedit.ExitOperational)
	// Redirect loop is capped.
	_, err = LoadIndex(ctx, IndexOptions{
		URL: srv.URL + "/loop", TrustKeyPath: e.trustKeyPath, CacheDir: t.TempDir(), Getenv: os.Getenv,
	})
	assertExitCode(t, err, configedit.ExitOperational)
	if redirects.Load() > int32(MaxIndexRedirects+1) {
		t.Fatalf("too many redirects followed: %d", redirects.Load())
	}
	// Non-loopback HTTP is rejected before fetching.
	_, err = LoadIndex(context.Background(), IndexOptions{
		URL: "http://example.com/plugin-index-v2.json", TrustKeyPath: e.trustKeyPath,
		CacheDir: t.TempDir(), Getenv: os.Getenv,
	})
	assertExitCode(t, err, configedit.ExitOperational)
}

func TestLoadIndexGracefulMissingSigOnHTTP(t *testing.T) {
	// A signed-required catalog fetched over HTTP with no .sig (404) fails as
	// unsigned unless --allow-unsigned; 404 for the sig is not an HTTP error.
	e := newTestEnv(t)
	bundle, _ := e.bundle(bundleSpec{Engine: "alpha", Version: "1.0.0", Sign: true})
	cat := useRemoteCatalogAssets(e.simpleCatalog("alpha", "1.0.0", bundle))
	_, data, _ := e.catalog(cat, false)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/plugin-index-v2.json" {
			_, _ = w.Write(data)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	opts := IndexOptions{
		URL: srv.URL + "/plugin-index-v2.json", TrustKeyPath: e.trustKeyPath,
		CacheDir: t.TempDir(), Getenv: os.Getenv,
	}
	err := func() error {
		_, err := LoadIndex(context.Background(), opts)
		return err
	}()
	assertExitCode(t, err, configedit.ExitValidation)
	opts.AllowUnsigned = true
	res, err := LoadIndex(context.Background(), opts)
	requireNoError(t, err, "unsigned over http")
	if !res.Unsigned {
		t.Fatal("expected unsigned")
	}
}

func TestDefaultHTTPClientHardening(t *testing.T) {
	c := DefaultHTTPClient()
	// No fixed wall-clock total timeout: large model downloads scale by size
	// and idle progress. Catalog fetches still get DefaultIndexTimeout via
	// fetchURLMaybe's context deadline.
	if c.Timeout != 0 {
		t.Fatalf("client timeout = %v, want 0 (no fixed total limit)", c.Timeout)
	}
	if c.CheckRedirect == nil {
		t.Fatal("redirect policy missing")
	}
	req, _ := http.NewRequest(http.MethodGet, "https://evil.example/x", nil)
	if err := c.CheckRedirect(req, make([]*http.Request, MaxIndexRedirects)); err == nil {
		t.Fatal("redirect cap not enforced")
	}
	viaHTTPS, _ := http.NewRequest(http.MethodGet, "https://example.test/index.json", nil)
	httpsNext, _ := http.NewRequest(http.MethodGet, "https://cdn.example.test/index.json", nil)
	if err := c.CheckRedirect(httpsNext, []*http.Request{viaHTTPS}); err != nil {
		t.Fatalf("HTTPS->HTTPS redirect rejected: %v", err)
	}
	for _, target := range []string{"http://127.0.0.1:8080/index.json", "http://localhost:8080/index.json", "http://example.com/index.json"} {
		next, _ := http.NewRequest(http.MethodGet, target, nil)
		if err := c.CheckRedirect(next, []*http.Request{viaHTTPS}); err == nil {
			t.Fatalf("HTTPS->%s downgrade accepted", target)
		}
	}
	viaLoopback, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:8080/index.json", nil)
	loopbackNext, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:8080/next.json", nil)
	if err := c.CheckRedirect(loopbackNext, []*http.Request{viaLoopback}); err != nil {
		t.Fatalf("loopback HTTP->loopback HTTP redirect rejected: %v", err)
	}
	tr, ok := c.Transport.(*http.Transport)
	if !ok || tr.TLSClientConfig == nil || tr.TLSClientConfig.MinVersion < 0x0304 {
		t.Fatal("TLS 1.3 minimum not configured")
	}
	if tr.DialContext == nil {
		t.Fatal("dial timeout missing")
	}
	if tr.TLSHandshakeTimeout <= 0 || tr.TLSHandshakeTimeout > 20*time.Second {
		t.Fatalf("TLS handshake timeout = %v", tr.TLSHandshakeTimeout)
	}
	if tr.ResponseHeaderTimeout <= 0 || tr.ResponseHeaderTimeout > 30*time.Second {
		t.Fatalf("response header timeout = %v", tr.ResponseHeaderTimeout)
	}
}

func TestDefaultDownloadTimeoutScalesWithSize(t *testing.T) {
	floor := defaultDownloadTimeout(0)
	if floor != defaultDownloadMinTimeout {
		t.Fatalf("zero-size budget = %v, want floor %v", floor, defaultDownloadMinTimeout)
	}
	model67 := defaultDownloadTimeout(67 << 20)
	if model67 <= DefaultIndexTimeout {
		t.Fatalf("67 MiB budget %v does not exceed old %v limit", model67, DefaultIndexTimeout)
	}
	if model67 <= floor {
		t.Fatalf("67 MiB budget %v does not scale above floor %v", model67, floor)
	}
	if model67 > time.Hour {
		t.Fatalf("67 MiB budget %v is unreasonably long", model67)
	}
	larger := defaultDownloadTimeout(128 << 20)
	if larger <= model67 {
		t.Fatalf("budget does not grow with size: 67MiB=%v 128MiB=%v", model67, larger)
	}
}

func assertNoDownloadArtifacts(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		t.Fatalf("read download dir: %v", err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("failed download left artifacts in %s: %v", dir, names)
	}
}

func TestDownloadAssetSlowStreamingWithIdleProgress(t *testing.T) {
	// Chunks arrive with gaps shorter than IdleTimeout, so the transfer keeps
	// resetting its idle timer even though total wall-clock time exceeds it.
	payload := bytes.Repeat([]byte("large-model-chunk-"), 64)
	hash := sha256HexBytes(payload)
	const chunk = 128
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		for off := 0; off < len(payload); off += chunk {
			end := off + chunk
			if end > len(payload) {
				end = len(payload)
			}
			if _, err := w.Write(payload[off:end]); err != nil {
				return
			}
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			if end < len(payload) {
				select {
				case <-time.After(50 * time.Millisecond):
				case <-r.Context().Done():
					return
				}
			}
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	asset := CatalogAsset{
		Variant: "data", OS: runtime.GOOS, Arch: runtime.GOARCH, URL: srv.URL + "/model.bin",
		SHA256: hash, Size: int64(len(payload)),
	}
	// Nine chunks with 50ms gaps take ~400ms total, well past the 200ms idle
	// limit; progress must keep the transfer alive.
	start := time.Now()
	p, hit, err := DownloadAsset(context.Background(), asset, DownloadOptions{
		Dir: dir, IdleTimeout: 200 * time.Millisecond, Timeout: 5 * time.Second,
	})
	requireNoError(t, err, "slow streaming download with progress")
	if hit || filepath.Base(p) != hash {
		t.Fatalf("download path=%s hit=%v", p, hit)
	}
	if elapsed := time.Since(start); elapsed < 300*time.Millisecond {
		t.Fatalf("stream finished too quickly (%v) to exercise idle progress", elapsed)
	}
	got, rerr := os.ReadFile(p)
	requireNoError(t, rerr, "read downloaded model")
	if !bytes.Equal(got, payload) {
		t.Fatal("downloaded payload mismatch")
	}
	entries, derr := os.ReadDir(dir)
	requireNoError(t, derr, "read download dir")
	if len(entries) != 1 || entries[0].Name() != hash {
		t.Fatalf("unexpected cache entries: %v", entries)
	}
}

func TestDownloadAssetIdleStallTimesOut(t *testing.T) {
	payload := bytes.Repeat([]byte("stall-payload"), 64)
	hash := sha256HexBytes(payload)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		if _, err := w.Write(payload[:64]); err != nil {
			return
		}
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()
	dir := t.TempDir()
	asset := CatalogAsset{
		Variant: "data", OS: runtime.GOOS, Arch: runtime.GOARCH, URL: srv.URL + "/model.bin",
		SHA256: hash, Size: int64(len(payload)),
	}
	start := time.Now()
	_, _, err := DownloadAsset(context.Background(), asset, DownloadOptions{
		Dir: dir, IdleTimeout: 80 * time.Millisecond, Timeout: 5 * time.Second,
	})
	if err == nil {
		t.Fatal("stalled download succeeded")
	}
	assertExitCode(t, err, configedit.ExitOperational)
	if !errors.Is(err, errDownloadStalled) {
		t.Fatalf("error = %v, want stalled timeout", err)
	}
	if msg := err.Error(); !strings.Contains(msg, "no data received") || !strings.Contains(msg, "timed out") {
		t.Fatalf("stall error lacks clear timeout message: %q", msg)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("stalled download took %v, idle timeout not enforced", elapsed)
	}
	assertNoDownloadArtifacts(t, dir)
}

func TestDownloadAssetOverallTimeoutOnTrickle(t *testing.T) {
	payload := bytes.Repeat([]byte("trickle"), 128)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		for range payload {
			if _, err := w.Write([]byte{'x'}); err != nil {
				return
			}
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			select {
			case <-time.After(15 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	asset := CatalogAsset{
		Variant: "data", OS: runtime.GOOS, Arch: runtime.GOARCH, URL: srv.URL + "/trickle.bin",
		SHA256: sha256HexBytes(payload), Size: int64(len(payload)),
	}
	// Trickle gaps (15ms) stay below the idle limit (500ms), so only the
	// overall transfer budget can stop it.
	start := time.Now()
	_, _, err := DownloadAsset(context.Background(), asset, DownloadOptions{
		Dir: dir, IdleTimeout: 500 * time.Millisecond, Timeout: 100 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("trickling download succeeded past total budget")
	}
	assertExitCode(t, err, configedit.ExitOperational)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want deadline exceeded", err)
	}
	if errors.Is(err, errDownloadStalled) {
		t.Fatalf("error = %v, classified as idle stall instead of total timeout", err)
	}
	if msg := err.Error(); !strings.Contains(msg, "timed out after") || !strings.Contains(msg, "100ms") {
		t.Fatalf("total timeout error lacks duration: %q", msg)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("total timeout took %v", elapsed)
	}
	assertNoDownloadArtifacts(t, dir)
}

func TestDownloadAssetContextCancellationCleansPartial(t *testing.T) {
	payload := bytes.Repeat([]byte("cancel-payload"), 64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		if _, err := w.Write(payload[:64]); err != nil {
			return
		}
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()
	dir := t.TempDir()
	asset := CatalogAsset{
		Variant: "data", OS: runtime.GOOS, Arch: runtime.GOARCH, URL: srv.URL + "/cancel.bin",
		SHA256: sha256HexBytes(payload), Size: int64(len(payload)),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, _, err := DownloadAsset(ctx, asset, DownloadOptions{
			Dir: dir, IdleTimeout: 5 * time.Second, Timeout: 10 * time.Second,
		})
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("download returned before cancellation: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled download succeeded")
		}
		assertExitCode(t, err, configedit.ExitOperational)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context canceled", err)
		}
		if msg := err.Error(); !strings.Contains(msg, "context canceled") {
			t.Fatalf("cancel error message unclear: %q", msg)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled download did not return promptly")
	}
	assertNoDownloadArtifacts(t, dir)
}

func TestParseCatalogValidation(t *testing.T) {
	e := newTestEnv(t)
	bundle, _ := e.bundle(bundleSpec{Engine: "alpha", Version: "1.0.0", Sign: true})
	base := func() *Catalog { return useRemoteCatalogAssets(e.simpleCatalog("alpha", "1.0.0", bundle)) }

	mutations := map[string]func(*Catalog){
		"empty plugins":   func(c *Catalog) { c.Plugins = map[string]CatalogPlugin{} },
		"bad schema":      func(c *Catalog) { c.SchemaVersion = 1 },
		"bad key":         func(c *Catalog) { c.Plugins["../x"] = c.Plugins["alpha"] },
		"engine mismatch": func(c *Catalog) { p := c.Plugins["alpha"]; p.Engine = "beta"; c.Plugins["alpha"] = p },
		"bad publisher":   func(c *Catalog) { p := c.Plugins["alpha"]; p.PublisherKey = "nope"; c.Plugins["alpha"] = p },
		"no versions":     func(c *Catalog) { p := c.Plugins["alpha"]; p.Versions = nil; c.Plugins["alpha"] = p },
		"bad version key": func(c *Catalog) {
			p := c.Plugins["alpha"]
			p.Versions["bad"] = p.Versions["1.0.0"]
			c.Plugins["alpha"] = p
		},
		"no assets": func(c *Catalog) {
			p := c.Plugins["alpha"]
			v := p.Versions["1.0.0"]
			v.Assets = nil
			p.Versions["1.0.0"] = v
			c.Plugins["alpha"] = p
		},
		"missing asset fields": func(c *Catalog) {
			p := c.Plugins["alpha"]
			v := p.Versions["1.0.0"]
			v.Assets[0].Variant = ""
			p.Versions["1.0.0"] = v
			c.Plugins["alpha"] = p
		},
		"duplicate asset": func(c *Catalog) {
			p := c.Plugins["alpha"]
			v := p.Versions["1.0.0"]
			v.Assets = append(v.Assets, v.Assets[0])
			p.Versions["1.0.0"] = v
			c.Plugins["alpha"] = p
		},
		"bad asset url": func(c *Catalog) {
			p := c.Plugins["alpha"]
			v := p.Versions["1.0.0"]
			v.Assets[0].URL = "http://example.com/x.tar.gz"
			p.Versions["1.0.0"] = v
			c.Plugins["alpha"] = p
		},
		"file asset in remote catalog": func(c *Catalog) {
			p := c.Plugins["alpha"]
			v := p.Versions["1.0.0"]
			v.Assets[0].URL = "file:///tmp/x.tar.gz"
			p.Versions["1.0.0"] = v
			c.Plugins["alpha"] = p
		},
		"missing plugin_version": func(c *Catalog) {
			p := c.Plugins["alpha"]
			v := p.Versions["1.0.0"]
			v.PluginVersion = ""
			p.Versions["1.0.0"] = v
			c.Plugins["alpha"] = p
		},
		"invalid plugin_version": func(c *Catalog) {
			p := c.Plugins["alpha"]
			v := p.Versions["1.0.0"]
			v.PluginVersion = "v1"
			p.Versions["1.0.0"] = v
			c.Plugins["alpha"] = p
		},
		"mismatched plugin_version": func(c *Catalog) {
			p := c.Plugins["alpha"]
			v := p.Versions["1.0.0"]
			v.PluginVersion = "9.9.9"
			p.Versions["1.0.0"] = v
			c.Plugins["alpha"] = p
		},
		"bare local path asset": func(c *Catalog) {
			p := c.Plugins["alpha"]
			v := p.Versions["1.0.0"]
			v.Assets[0].URL = "/tmp/x.tar.gz"
			p.Versions["1.0.0"] = v
			c.Plugins["alpha"] = p
		},
		"bad asset sha": func(c *Catalog) {
			p := c.Plugins["alpha"]
			v := p.Versions["1.0.0"]
			v.Assets[0].SHA256 = "abc"
			p.Versions["1.0.0"] = v
			c.Plugins["alpha"] = p
		},
		"zero asset size": func(c *Catalog) {
			p := c.Plugins["alpha"]
			v := p.Versions["1.0.0"]
			v.Assets[0].Size = 0
			p.Versions["1.0.0"] = v
			c.Plugins["alpha"] = p
		},
		"bad min voicego": func(c *Catalog) {
			p := c.Plugins["alpha"]
			v := p.Versions["1.0.0"]
			v.MinVoicego = "nope"
			p.Versions["1.0.0"] = v
			c.Plugins["alpha"] = p
		},
	}
	for name, fn := range mutations {
		t.Run(name, func(t *testing.T) {
			c := base()
			fn(c)
			data, err := json.Marshal(c)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ParseCatalog(data); err == nil {
				t.Fatalf("ParseCatalog(%s) succeeded", name)
			}
			assertExitCode(t, func() error { _, err := ParseCatalog(data); return err }(), configedit.ExitValidation)
		})
	}
	// Trailing JSON is rejected.
	data, _ := json.Marshal(base())
	if _, err := ParseCatalog(append(data, []byte("{}")...)); err == nil {
		t.Fatal("trailing JSON accepted")
	}
	if _, err := ParseCatalog(nil); err == nil {
		t.Fatal("empty catalog accepted")
	}
	if _, err := ParseCatalog(data); err != nil {
		t.Fatalf("valid catalog rejected: %v", err)
	}
	// publisher_key is optional: a catalog entry without one is valid and is
	// verified under the local trust ring at install/update time.
	noPublisher := base()
	p := noPublisher.Plugins["alpha"]
	p.PublisherKey = ""
	noPublisher.Plugins["alpha"] = p
	npData, err := json.Marshal(noPublisher)
	requireNoError(t, err, "marshal no-publisher catalog")
	if _, err := ParseCatalog(npData); err != nil {
		t.Fatalf("catalog without publisher_key rejected: %v", err)
	}
	// Build metadata differences are semver-equivalent.
	buildMeta := base()
	p = buildMeta.Plugins["alpha"]
	v := p.Versions["1.0.0"]
	v.PluginVersion = "1.0.0+build.7"
	p.Versions["1.0.0"] = v
	buildMeta.Plugins["alpha"] = p
	bmData, err := json.Marshal(buildMeta)
	requireNoError(t, err, "marshal build metadata catalog")
	if _, err := ParseCatalog(bmData); err != nil {
		t.Fatalf("semver-equivalent plugin_version rejected: %v", err)
	}
	// Local catalog indexes may reference local file assets; standalone/remote
	// parsing rejects them.
	localCat := e.simpleCatalog("alpha", "1.0.0", bundle)
	localData, err := json.Marshal(localCat)
	requireNoError(t, err, "marshal local catalog")
	if _, err := ParseCatalog(localData); err == nil {
		t.Fatal("ParseCatalog accepted file:// asset in strict remote mode")
	}
	if _, err := parseCatalog(localData, true); err != nil {
		t.Fatalf("local catalog with file:// asset rejected: %v", err)
	}
	for name, rawURL := range map[string]string{
		"host":       "file://localhost/tmp/x.tar.gz",
		"relative":   "file:relative/x.tar.gz",
		"with query": "file:///tmp/x.tar.gz?x=1",
		"with frag":  "file:///tmp/x.tar.gz#x",
		"empty path": "file://",
	} {
		badCat := e.simpleCatalog("alpha", "1.0.0", bundle)
		p := badCat.Plugins["alpha"]
		v := p.Versions["1.0.0"]
		v.Assets[0].URL = rawURL
		p.Versions["1.0.0"] = v
		badCat.Plugins["alpha"] = p
		badData, err := json.Marshal(badCat)
		requireNoError(t, err, "marshal bad local URL")
		if _, err := parseCatalog(badData, true); err == nil {
			t.Fatalf("bad local file URL %q accepted", rawURL)
		}
		_ = name
	}
}

func TestCatalogSelectionHelpers(t *testing.T) {
	e := newTestEnv(t)
	bundle, _ := e.bundle(bundleSpec{Engine: "alpha", Version: "1.0.0", Sign: true})
	cat := e.simpleCatalog("alpha", "1.0.0", bundle)
	p := cat.Plugins["alpha"]
	p.DisplayName = "Alpha Speech"
	p.Tags = []string{"tts"}
	for _, ver := range []string{"2.0.0", "0.9.0"} {
		v := p.Versions["1.0.0"]
		v.PluginVersion = ver
		p.Versions[ver] = v
	}
	p.Versions["3.0.0"] = CatalogVersion{
		PluginVersion:  "3.0.0",
		EngineProtocol: &EngineProtocolRange{Major: 2, MinMinor: 0},
		Assets:         p.Versions["1.0.0"].Assets,
	}
	future := p.Versions["3.1.0"]
	future.MinVoicego = "9.0.0"
	p.Versions["3.1.0"] = future
	cat.Plugins["alpha"] = p

	if key, cp, ok := cat.LookupPlugin("Alpha Speech"); !ok || key != "alpha" || cp.DisplayName != "Alpha Speech" {
		t.Fatalf("LookupPlugin display name failed")
	}
	if _, _, ok := cat.LookupPlugin("missing"); ok {
		t.Fatal("LookupPlugin matched missing plugin")
	}
	if got := p.CompatibleVersions("2.7.0"); strings.Join(got, ",") != "2.0.0,1.0.0,0.9.0" {
		t.Fatalf("CompatibleVersions = %v", got)
	}
	v, err := p.SelectVersion("alpha", "", "2.7.0")
	requireNoError(t, err, "select newest compatible")
	if v.PluginVersion != "2.0.0" {
		t.Fatalf("selected version %s", v.PluginVersion)
	}
	if _, err := p.SelectVersion("alpha", "3.0.0", "2.7.0"); err == nil {
		t.Fatal("incompatible requested version accepted")
	}
	if _, err := p.SelectVersion("alpha", "4.0.0", "2.7.0"); err == nil {
		t.Fatal("missing requested version accepted")
	}
	if got := cat.Search("alpha speech"); len(got) != 1 || got[0] != "alpha" {
		t.Fatalf("Search display name = %v", got)
	}
	if got := cat.Search("tts"); len(got) != 1 {
		t.Fatalf("Search tag = %v", got)
	}
	if got := cat.Search("nomatch"); len(got) != 0 {
		t.Fatalf("Search nomatch = %v", got)
	}
	if got := cat.Search(""); len(got) != 1 {
		t.Fatalf("Search empty = %v", got)
	}

	// Asset selection: bundled preferred, variant override, unsupported
	// archives skipped with warning, missing arch error exit 4.
	req := mustHostReq(t, `{"os":"linux","arch":"amd64","glibcxx_max":null,"bundled_libs":[]}`)
	baseAsset := CatalogAsset{Variant: "bundled", OS: "linux", Arch: "amd64", URL: "https://example.test/a.tar.gz", SHA256: strings.Repeat("a", 64), Size: 10, HostRequirements: req}
	cv := &CatalogVersion{Assets: []CatalogAsset{
		{Variant: "native", OS: "linux", Arch: "amd64", URL: "https://example.test/n.tar.gz", SHA256: strings.Repeat("a", 64), Size: 10, HostRequirements: req},
		{Variant: "distro", OS: "linux", Arch: "amd64", URL: "https://example.test/d.tar.gz", SHA256: strings.Repeat("a", 64), Size: 10, HostRequirements: req},
		baseAsset,
	}}
	got, _, err := SelectAsset(cv, "linux", "amd64", "")
	requireNoError(t, err, "select bundled")
	if got.Variant != "bundled" {
		t.Fatalf("selected variant %s", got.Variant)
	}
	got, _, err = SelectAsset(cv, "linux", "amd64", "distro")
	requireNoError(t, err, "select distro override")
	if got.Variant != "distro" {
		t.Fatalf("override variant %s", got.Variant)
	}
	_, _, err = SelectAsset(cv, "linux", "amd64", "missing")
	assertExitCode(t, err, configedit.ExitRuntime)
	cv2 := &CatalogVersion{Assets: []CatalogAsset{{Variant: "bundled", OS: "linux", Arch: "amd64", URL: "https://example.test/a.zip", SHA256: strings.Repeat("a", 64), Size: 10, HostRequirements: req}}}
	_, warns, err := SelectAsset(cv2, "linux", "amd64", "")
	assertExitCode(t, err, configedit.ExitRuntime)
	if len(warns) != 1 || !strings.Contains(warns[0], "unsupported archive format") {
		t.Fatalf("skip warnings = %v", warns)
	}

	// Local URL handling.
	path, local, err := CatalogAssetURL(CatalogAsset{URL: "file:///abs/path.tar.gz"})
	requireNoError(t, err, "file url")
	if !local || path != "/abs/path.tar.gz" {
		t.Fatalf("asset url = %q local=%v", path, local)
	}
	if err := ValidateAssetURL("http://example.com/x.tar.gz"); err == nil {
		t.Fatal("non-loopback http accepted")
	}
	if err := ValidateAssetURL("file:///abs/path.tar.gz"); err == nil {
		t.Fatal("file URL accepted as remote asset URL")
	}
	if _, _, err := CatalogAssetURL(CatalogAsset{URL: "file://localhost/abs/path.tar.gz"}); err == nil {
		t.Fatal("file URL with host accepted")
	}
	if runtime.GOOS == "" {
		t.Fatal("unreachable")
	}
}

func TestDownloadAssetLocalAndCache(t *testing.T) {
	e := newTestEnv(t)
	bundle, _ := e.bundle(bundleSpec{Engine: "alpha", Version: "1.0.0", Sign: true})
	data, err := os.ReadFile(bundle)
	if err != nil {
		t.Fatal(err)
	}
	asset := CatalogAsset{
		Variant: "bundled", OS: runtime.GOOS, Arch: runtime.GOARCH,
		URL: "file://" + bundle, SHA256: sha256HexBytes(data), Size: int64(len(data)),
	}
	dir := filepath.Join(e.parent, "dl")
	opts := DownloadOptions{Dir: dir}
	p, hit, err := DownloadAsset(context.Background(), asset, opts)
	requireNoError(t, err, "download local asset")
	if hit {
		t.Fatal("first download reported cache hit")
	}
	if filepath.Base(p) != asset.SHA256 {
		t.Fatalf("cache filename = %s", filepath.Base(p))
	}
	if mode := modeOf(t, p); mode != 0o600 {
		t.Fatalf("cached mode = %04o", mode)
	}
	if mode := modeOf(t, dir); mode != 0o700 {
		t.Fatalf("cache dir mode = %04o", mode)
	}
	// Second call hits cache.
	_, hit, err = DownloadAsset(context.Background(), asset, opts)
	requireNoError(t, err, "cached download")
	if !hit {
		t.Fatal("second download missed cache")
	}
	// Offline cache hit.
	_, hit, err = DownloadAsset(context.Background(), asset, DownloadOptions{Dir: dir, Offline: true})
	requireNoError(t, err, "offline cached download")
	if !hit {
		t.Fatal("offline download missed cache")
	}
	// Offline cache miss.
	asset2 := asset
	asset2.SHA256 = strings.Repeat("0", 64)
	_, _, err = DownloadAsset(context.Background(), asset2, DownloadOptions{Dir: dir, Offline: true})
	assertExitCode(t, err, configedit.ExitOperational)
	// Corrupt cached file is redownloaded.
	writeTestFile(t, p, []byte("corrupt"), 0o600)
	_, hit, err = DownloadAsset(context.Background(), asset, opts)
	requireNoError(t, err, "redownload corrupt cache")
	if hit {
		t.Fatal("corrupt cache reported as hit")
	}
	// Wrong expected hash fails validation and leaves no .part.
	bad := asset
	bad.SHA256 = strings.Repeat("b", 64)
	_, _, err = DownloadAsset(context.Background(), bad, DownloadOptions{Dir: dir})
	assertExitCode(t, err, configedit.ExitValidation)
	entries, rerr := os.ReadDir(dir)
	requireNoError(t, rerr, "read download cache dir")
	for _, ent := range entries {
		if ent.Name() == bad.SHA256 {
			t.Fatal("bad file activated in cache")
		}
		if strings.HasSuffix(ent.Name(), ".part") || strings.HasPrefix(ent.Name(), ".voicego") {
			t.Fatalf("partial/temp file left behind: %s", ent.Name())
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, bad.SHA256)); err == nil {
		t.Fatal("bad file activated in cache")
	}
	// Wrong size fails validation.
	badSize := asset
	badSize.Size = asset.Size + 1
	_, _, err = DownloadAsset(context.Background(), badSize, DownloadOptions{Dir: dir})
	assertExitCode(t, err, configedit.ExitValidation)
	// Invalid asset metadata rejected.
	if _, _, err := DownloadAsset(context.Background(), CatalogAsset{URL: asset.URL, SHA256: "zz", Size: 1}, opts); ExitCode(err) != configedit.ExitValidation {
		t.Fatalf("bad sha error: %v", err)
	}
	if _, _, err := DownloadAsset(context.Background(), CatalogAsset{URL: asset.URL, SHA256: asset.SHA256, Size: 0}, opts); ExitCode(err) != configedit.ExitValidation {
		t.Fatalf("bad size error: %v", err)
	}
	// VerifyLocalBundleHash.
	if err := VerifyLocalBundleHash(bundle, asset.SHA256, asset.Size); err != nil {
		t.Fatalf("VerifyLocalBundleHash: %v", err)
	}
	if err := VerifyLocalBundleHash(bundle, strings.Repeat("c", 64), asset.Size); ExitCode(err) != configedit.ExitValidation {
		t.Fatalf("VerifyLocalBundleHash mismatch: %v", err)
	}
}

func TestDownloadAssetHTTP(t *testing.T) {
	e := newTestEnv(t)
	bundle, _ := e.bundle(bundleSpec{Engine: "alpha", Version: "1.0.0", Sign: true})
	data, err := os.ReadFile(bundle)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	}))
	defer srv.Close()
	asset := CatalogAsset{
		Variant: "bundled", OS: runtime.GOOS, Arch: runtime.GOARCH, URL: srv.URL + "/a.tar.gz",
		SHA256: sha256HexBytes(data), Size: int64(len(data)),
	}
	p, hit, err := DownloadAsset(context.Background(), asset, DownloadOptions{Dir: filepath.Join(e.parent, "httpdl")})
	requireNoError(t, err, "http download")
	if hit || filepath.Base(p) != asset.SHA256 {
		t.Fatalf("http download hit=%v path=%s", hit, p)
	}
	// 404 is operational.
	missing := asset
	missing.URL = srv.URL + "/missing"
	_, _, err = DownloadAsset(context.Background(), missing, DownloadOptions{Dir: filepath.Join(e.parent, "httpdl2")})
	assertExitCode(t, err, configedit.ExitOperational)
	// Empty Dir resolves through XDG downloads dir.
	p, _, err = DownloadAsset(context.Background(), asset, DownloadOptions{Getenv: os.Getenv})
	requireNoError(t, err, "default download dir")
	if filepath.Dir(p) != e.paths.DownloadsDir() {
		t.Fatalf("default download dir = %s", filepath.Dir(p))
	}
}

func TestDownloadAssetConcurrentSameHashIsolation(t *testing.T) {
	// Regression: concurrent downloads of the same pinned hash must use unique
	// temp files and only rename verified bytes into the shared cache entry.
	// Bad sources must never be able to publish their unverified bytes.
	good := bytes.Repeat([]byte("good-data-"), 8192)
	bad := bytes.Repeat([]byte("BAD!-data-"), 8192)
	if len(good) != len(bad) {
		t.Fatal("test fixtures must have equal length")
	}
	goodHash := sha256HexBytes(good)
	const workers = 8
	for round := 0; round < 3; round++ {
		dir := filepath.Join(t.TempDir(), "downloads")
		var arrived atomic.Int32
		var releaseOnce sync.Once
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if arrived.Add(1) >= workers {
				releaseOnce.Do(func() { close(release) })
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			body := good
			if r.URL.Path == "/bad" {
				body = bad
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			for off := 0; off < len(body); off += 4096 {
				end := off + 4096
				if end > len(body) {
					end = len(body)
				}
				if _, err := w.Write(body[off:end]); err != nil {
					return
				}
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
				select {
				case <-time.After(200 * time.Microsecond):
				case <-r.Context().Done():
					return
				}
			}
		}))
		assetGood := CatalogAsset{
			Variant: "bundled", OS: runtime.GOOS, Arch: runtime.GOARCH,
			URL: srv.URL + "/good", SHA256: goodHash, Size: int64(len(good)),
		}
		assetBad := assetGood
		assetBad.URL = srv.URL + "/bad"
		errs := make([]error, workers)
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				a := assetGood
				if i%2 == 1 {
					a = assetBad
				}
				_, _, errs[i] = DownloadAsset(context.Background(), a, DownloadOptions{Dir: dir})
			}(i)
		}
		wg.Wait()
		srv.Close()
		for i, err := range errs {
			if i%2 == 0 {
				if err != nil {
					t.Fatalf("round %d good worker %d: %v", round, i, err)
				}
				continue
			}
			assertExitCode(t, err, configedit.ExitValidation)
		}
		dest := filepath.Join(dir, goodHash)
		got, err := os.ReadFile(dest)
		requireNoError(t, err, "read verified cache entry")
		if !bytes.Equal(got, good) {
			t.Fatalf("round %d: cache entry corrupted by concurrent download", round)
		}
		entries, err := os.ReadDir(dir)
		requireNoError(t, err, "read cache dir")
		if len(entries) != 1 || entries[0].Name() != goodHash {
			var names []string
			for _, ent := range entries {
				names = append(names, ent.Name())
			}
			t.Fatalf("round %d: unexpected cache entries %v", round, names)
		}
	}
}

func TestCatalogSearchViewsSkipEtc(t *testing.T) {
	// Ensure ParseCatalog tolerates unknown fields (forward compatibility).
	e := newTestEnv(t)
	bundle, _ := e.bundle(bundleSpec{Engine: "alpha", Version: "1.0.0", Sign: true})
	cat := useRemoteCatalogAssets(e.simpleCatalog("alpha", "1.0.0", bundle))
	raw, _ := json.Marshal(cat)
	raw = []byte(strings.Replace(string(raw), `"schema_version":1`, `"schema_version":1,"future_field":{"x":1}`, 1))
	if _, err := ParseCatalog(raw); err != nil {
		t.Fatalf("unknown catalog field rejected: %v", err)
	}
}

func TestHTTPErrorBodiesNotIncludedInErrors(t *testing.T) {
	e := newTestEnv(t)
	bundle, _ := e.bundle(bundleSpec{Engine: "alpha", Version: "1.0.0", Sign: true})
	cat := useRemoteCatalogAssets(e.simpleCatalog("alpha", "1.0.0", bundle))
	_, data, sig := e.catalog(cat, true)
	canary := "REMOTE-BODY-CANARY\x1b[31mRed\x1b]0;TITLE\x07\u009b2J\u009d0;x\x7f"
	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(canary))
			return
		}
		switch r.URL.Path {
		case "/plugin-index-v2.json":
			_, _ = w.Write(data)
		case "/plugin-index-v2.json.sig":
			_, _ = w.Write(sig)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	bad := func(label string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: expected error", label)
		}
		msg := err.Error()
		if !strings.Contains(msg, "HTTP 502") {
			t.Fatalf("%s: missing status: %q", label, msg)
		}
		if strings.Contains(msg, "REMOTE-BODY-CANARY") {
			t.Fatalf("%s: error embeds remote response body: %q", label, msg)
		}
		if strings.ContainsAny(msg, "\x1b\x07\x7f\u009b\u009d\u0085") {
			t.Fatalf("%s: error contains control characters: %q", label, msg)
		}
	}
	fail.Store(true)
	asset := CatalogAsset{
		Variant: "bundled", OS: runtime.GOOS, Arch: runtime.GOARCH,
		URL: srv.URL + "/asset.tar.gz", SHA256: strings.Repeat("a", 64), Size: 16,
	}
	_, _, derr := DownloadAsset(context.Background(), asset, DownloadOptions{Dir: t.TempDir()})
	assertExitCode(t, derr, configedit.ExitOperational)
	bad("DownloadAsset", derr)

	cacheDir := t.TempDir()
	opts := IndexOptions{
		URL: srv.URL + "/plugin-index-v2.json", TrustKeyPath: e.trustKeyPath,
		CacheDir: cacheDir, Getenv: os.Getenv,
	}
	_, cerr := LoadIndex(context.Background(), opts)
	assertExitCode(t, cerr, configedit.ExitOperational)
	bad("LoadIndex", cerr)

	// A warm cache fallback warning must not carry the remote response body either.
	fail.Store(false)
	if _, err := LoadIndex(context.Background(), opts); err != nil {
		t.Fatalf("warm cache LoadIndex: %v", err)
	}
	fail.Store(true)
	res, err := LoadIndex(context.Background(), opts)
	requireNoError(t, err, "LoadIndex cache fallback")
	if !res.FromCache || len(res.Warnings) == 0 {
		t.Fatalf("fallback result = %+v", res)
	}
	for _, w := range res.Warnings {
		if strings.Contains(w, "REMOTE-BODY-CANARY") {
			t.Fatalf("fallback warning embeds remote response body: %q", w)
		}
		if strings.ContainsAny(w, "\x1b\x07\x7f\u009b\u009d\u0085") {
			t.Fatalf("fallback warning contains control characters: %q", w)
		}
	}
}
