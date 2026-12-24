package pluginmgr

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func progressTestHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestDownloadAssetProgressEvents(t *testing.T) {
	payload := bytes.Repeat([]byte("progress-payload-"), 4096)
	hash := progressTestHash(payload)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	dir := t.TempDir()
	asset := CatalogAsset{
		Variant: "data", OS: runtime.GOOS, Arch: runtime.GOARCH,
		URL:    srv.URL + "/models/voice.tar.zst?token=1",
		SHA256: hash, Size: int64(len(payload)),
	}
	var events []DownloadProgress
	opts := DownloadOptions{
		Dir:      dir,
		Progress: func(p DownloadProgress) { events = append(events, p) },
	}
	path, hit, err := DownloadAsset(context.Background(), asset, opts)
	if err != nil {
		t.Fatalf("DownloadAsset: %v", err)
	}
	if hit {
		t.Fatal("fresh download reported cache hit")
	}
	if len(events) < 3 {
		t.Fatalf("progress events = %d, want start + progress + complete: %+v", len(events), events)
	}
	first, last := events[0], events[len(events)-1]
	if first.Phase != DownloadPhaseStart || first.Bytes != 0 || first.Total != asset.Size || first.Label != "voice.tar.zst" {
		t.Fatalf("start event = %+v", first)
	}
	if last.Phase != DownloadPhaseComplete || last.Bytes != asset.Size || last.Total != asset.Size || last.Label != "voice.tar.zst" {
		t.Fatalf("complete event = %+v", last)
	}
	var prev int64
	progressEvents := 0
	for _, ev := range events[1 : len(events)-1] {
		if ev.Phase != DownloadPhaseProgress {
			t.Fatalf("middle event phase = %v: %+v", ev.Phase, ev)
		}
		if ev.Total != asset.Size || ev.Label != "voice.tar.zst" {
			t.Fatalf("progress event = %+v", ev)
		}
		if ev.Bytes < prev || ev.Bytes > asset.Size {
			t.Fatalf("progress bytes not monotonic: prev=%d got=%d", prev, ev.Bytes)
		}
		prev = ev.Bytes
		progressEvents++
	}
	if progressEvents == 0 || prev != asset.Size {
		t.Fatalf("progress events = %d, final progress bytes = %d, want %d", progressEvents, prev, asset.Size)
	}
	got, rerr := os.ReadFile(path)
	if rerr != nil {
		t.Fatalf("read cached download: %v", rerr)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("downloaded payload mismatch")
	}

	// A cache hit must not emit progress events.
	events = nil
	if _, hit, err = DownloadAsset(context.Background(), asset, opts); err != nil || !hit {
		t.Fatalf("cached DownloadAsset: hit=%v err=%v", hit, err)
	}
	if len(events) != 0 {
		t.Fatalf("cached download emitted progress: %+v", events)
	}
}

func TestDownloadAssetProgressFailureEvent(t *testing.T) {
	payload := bytes.Repeat([]byte("mismatch-"), 2048)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	asset := CatalogAsset{
		Variant: "data", OS: runtime.GOOS, Arch: runtime.GOARCH,
		URL:    srv.URL + "/model.bin",
		SHA256: progressTestHash([]byte("different")), Size: int64(len(payload)),
	}
	var events []DownloadProgress
	_, _, err := DownloadAsset(context.Background(), asset, DownloadOptions{
		Dir:      t.TempDir(),
		Progress: func(p DownloadProgress) { events = append(events, p) },
	})
	if err == nil {
		t.Fatal("hash mismatch download succeeded")
	}
	if len(events) < 2 {
		t.Fatalf("events = %+v, want start + failed", events)
	}
	if events[0].Phase != DownloadPhaseStart || events[0].Total != asset.Size {
		t.Fatalf("start event = %+v", events[0])
	}
	last := events[len(events)-1]
	if last.Phase != DownloadPhaseFailed || last.Bytes != asset.Size || last.Total != asset.Size {
		t.Fatalf("failed event = %+v", last)
	}
	for _, ev := range events {
		if ev.Phase == DownloadPhaseComplete {
			t.Fatalf("failed download emitted complete: %+v", events)
		}
	}

	// HTTP failure after start also terminates with Failed.
	srv404 := httptest.NewServer(http.NotFoundHandler())
	defer srv404.Close()
	missing := asset
	missing.URL = srv404.URL + "/missing"
	events = nil
	if _, _, err := DownloadAsset(context.Background(), missing, DownloadOptions{
		Dir:      t.TempDir(),
		Progress: func(p DownloadProgress) { events = append(events, p) },
	}); err == nil {
		t.Fatal("404 download succeeded")
	}
	if len(events) != 2 || events[0].Phase != DownloadPhaseStart || events[1].Phase != DownloadPhaseFailed || events[1].Bytes != 0 {
		t.Fatalf("404 events = %+v", events)
	}
}

func TestDownloadAssetWithoutProgressCallback(t *testing.T) {
	payload := []byte("no-progress-callback")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer srv.Close()
	asset := CatalogAsset{
		Variant: "data", OS: runtime.GOOS, Arch: runtime.GOARCH,
		URL:    srv.URL + "/model.bin",
		SHA256: progressTestHash(payload), Size: int64(len(payload)),
	}
	path, hit, err := DownloadAsset(context.Background(), asset, DownloadOptions{Dir: t.TempDir()})
	if err != nil || hit {
		t.Fatalf("DownloadAsset without progress: hit=%v err=%v", hit, err)
	}
	got, rerr := os.ReadFile(path)
	if rerr != nil || !bytes.Equal(got, payload) {
		t.Fatalf("downloaded payload = %q err=%v", got, rerr)
	}
}

func TestLoadIndexProgressEvents(t *testing.T) {
	e := newTestEnv(t)
	bundle, _ := e.bundle(bundleSpec{Engine: "alpha", Version: "1.0.0", Sign: true})
	cat := useRemoteCatalogAssets(e.simpleCatalog("alpha", "1.0.0", bundle))
	idxPath, data, _ := e.catalog(cat, false)
	if idxPath == "" || len(data) == 0 {
		t.Fatal("empty catalog fixture")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/plugin-index.json" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		_, _ = w.Write(data)
	}))
	defer srv.Close()

	var events []DownloadProgress
	res, err := LoadIndex(context.Background(), IndexOptions{
		URL:           srv.URL + "/plugin-index.json",
		AllowUnsigned: true,
		CacheDir:      t.TempDir(),
		Getenv:        os.Getenv,
		Progress:      func(p DownloadProgress) { events = append(events, p) },
	})
	if err != nil {
		t.Fatalf("LoadIndex: %v", err)
	}
	if res == nil || !res.Unsigned {
		t.Fatalf("LoadIndex result = %+v", res)
	}
	if len(events) < 2 {
		t.Fatalf("catalog progress events = %+v", events)
	}
	first, last := events[0], events[len(events)-1]
	if first.Phase != DownloadPhaseStart || first.Label != "plugin-index.json" || first.Total != int64(len(data)) {
		t.Fatalf("catalog start event = %+v", first)
	}
	if last.Phase != DownloadPhaseComplete || last.Label != "plugin-index.json" || last.Bytes != int64(len(data)) || last.Total != int64(len(data)) {
		t.Fatalf("catalog complete event = %+v", last)
	}
}

func TestDownloadLabelFromURL(t *testing.T) {
	const fallback = "plugin 1.0"
	cases := []struct {
		name     string
		raw      string
		fallback string
		want     string
	}{
		{name: "root path with token", raw: "https://example.com/?token=SECRET", fallback: fallback, want: fallback},
		{name: "empty path with query", raw: "https://example.com?token=SECRET", fallback: fallback, want: fallback},
		{name: "root path with userinfo", raw: "https://user:pass@example.com/", fallback: fallback, want: fallback},
		{name: "userinfo with file path", raw: "https://user:pass@example.com/releases/plugin-1.0.tar.gz", fallback: fallback, want: "plugin-1.0.tar.gz"},
		{name: "normal url with path and query", raw: "https://example.com/releases/plugin-1.0.tar.gz?token=SECRET", fallback: fallback, want: "plugin-1.0.tar.gz"},
		{name: "url with bad query escape", raw: "https://example.com/plugin.tar.gz?token=%zz", fallback: fallback, want: "plugin.tar.gz"},
		{name: "malformed url path", raw: "https://example.com/%zz?token=SECRET", fallback: fallback, want: fallback},
		{name: "local path", raw: "/tmp/downloads/plugin-1.0.tar.gz", fallback: fallback, want: "plugin-1.0.tar.gz"},
		{name: "relative path", raw: "downloads/plugin-1.0.tar.gz", fallback: fallback, want: "plugin-1.0.tar.gz"},
		{name: "empty string", raw: "", fallback: fallback, want: fallback},
		{name: "blank string no fallback", raw: "   ", fallback: "", want: "download"},
		{name: "root url no fallback", raw: "https://example.com/?token=SECRET", fallback: "", want: "download"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := downloadLabelFromURL(tc.raw, tc.fallback)
			if got != tc.want {
				t.Fatalf("downloadLabelFromURL(%q, %q) = %q, want %q", tc.raw, tc.fallback, got, tc.want)
			}
			for _, secret := range []string{"token=", "?", "user:", "user@", "pass@", "@"} {
				if strings.Contains(got, secret) {
					t.Fatalf("label %q leaks %q", got, secret)
				}
			}
		})
	}
}
