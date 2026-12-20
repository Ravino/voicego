package metrics

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestExpositionCacheFreshHitAndTTLExpiry(t *testing.T) {
	reg := New()
	reg.RequestCompleted()
	c := NewExpositionCache(reg, time.Minute)

	// Controllable clock (single test goroutine).
	now := time.Unix(1000, 0)
	c.now = func() time.Time { return now }

	var renders atomic.Int32
	c.render = func() []byte {
		renders.Add(1)
		var b strings.Builder
		reg.writePrometheus(&b)
		return []byte(b.String())
	}

	b1, err := c.Render(t.Context())
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if !strings.Contains(string(b1), "voicegod_requests_completed_total 1") {
		t.Fatalf("first render lacks counter: %s", b1)
	}
	reg.RequestCompleted()
	now = now.Add(30 * time.Second)
	b2, err := c.Render(t.Context())
	if err != nil {
		t.Fatalf("Render cached: %v", err)
	}
	if string(b2) != string(b1) {
		t.Fatal("cached render changed within TTL")
	}
	if got := renders.Load(); got != 1 {
		t.Fatalf("renders within TTL = %d, want 1", got)
	}

	now = now.Add(31 * time.Second)
	b3, err := c.Render(t.Context())
	if err != nil {
		t.Fatalf("Render after TTL: %v", err)
	}
	if !strings.Contains(string(b3), "voicegod_requests_completed_total 2") {
		t.Fatalf("render after TTL lacks updated counter: %s", b3)
	}
	if got := renders.Load(); got != 2 {
		t.Fatalf("renders after TTL = %d, want 2", got)
	}
}

func TestExpositionCacheZeroTTLRendersPerScrape(t *testing.T) {
	reg := New()
	c := NewExpositionCache(reg, 0)
	if c.TTL() != 0 {
		t.Fatalf("TTL = %v, want 0", c.TTL())
	}
	reg.RequestCompleted()
	b1, err := c.Render(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b1), "voicegod_requests_completed_total 1") {
		t.Fatalf("first scrape: %s", b1)
	}
	reg.RequestCompleted()
	b2, err := c.Render(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b2), "voicegod_requests_completed_total 2") {
		t.Fatalf("second scrape did not re-render: %s", b2)
	}
}

func TestExpositionCacheZeroTTLConcurrentScrapeWaitsForFresh(t *testing.T) {
	reg := New()
	c := NewExpositionCache(reg, 0)

	var renders atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	c.render = func() []byte {
		switch renders.Add(1) {
		case 1:
			return []byte("old")
		case 2:
			close(started)
			<-release
			return []byte("new")
		default:
			return []byte("newer")
		}
	}

	old, err := c.Render(t.Context())
	if err != nil || string(old) != "old" {
		t.Fatalf("prime Render = %q, %v", old, err)
	}

	refreshDone := make(chan string, 1)
	go func() {
		b, rerr := c.Render(context.Background())
		if rerr != nil {
			t.Errorf("refresh Render: %v", rerr)
		}
		refreshDone <- string(b)
	}()
	<-started

	// A concurrent scrape while the refresh is blocked must not return the
	// stale "old" body with ttl == 0; it waits and shares the fresh copy.
	type result struct {
		body string
		err  error
	}
	waiterDone := make(chan result, 1)
	go func() {
		b, rerr := c.Render(context.Background())
		waiterDone <- result{string(b), rerr}
	}()

	select {
	case r := <-waiterDone:
		t.Fatalf("ttl=0 scrape returned %q (err=%v) during in-flight refresh; want wait for fresh copy", r.body, r.err)
	case <-time.After(30 * time.Millisecond):
	}

	close(release)
	if got := <-refreshDone; got != "new" {
		t.Fatalf("refresh body = %q, want new", got)
	}
	r := <-waiterDone
	if r.err != nil || r.body != "new" {
		t.Fatalf("waiter = %q, %v; want new, nil", r.body, r.err)
	}
	if got := renders.Load(); got != 2 {
		t.Fatalf("renders = %d, want 2 (single-flight shared fresh copy)", got)
	}
}

func TestExpositionCacheZeroTTLFailedRefreshNeverReturnsStale(t *testing.T) {
	reg := New()
	c := NewExpositionCache(reg, 0)

	var renders atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	c.render = func() []byte {
		switch renders.Add(1) {
		case 1:
			return []byte("old")
		case 2:
			close(started)
			<-release
			panic("refresh failed")
		default:
			panic("refresh still failing")
		}
	}

	old, err := c.Render(t.Context())
	if err != nil || string(old) != "old" {
		t.Fatalf("prime Render = %q, %v", old, err)
	}

	refreshErr := make(chan error, 1)
	go func() {
		_, rerr := c.Render(context.Background())
		refreshErr <- rerr
	}()
	<-started

	waiterDone := make(chan struct {
		body string
		err  error
	}, 1)
	go func() {
		b, rerr := c.Render(context.Background())
		waiterDone <- struct {
			body string
			err  error
		}{string(b), rerr}
	}()

	select {
	case r := <-waiterDone:
		t.Fatalf("ttl=0 scrape returned %q (err=%v) during in-flight refresh; want wait", r.body, r.err)
	case <-time.After(30 * time.Millisecond):
	}

	close(release)
	if rerr := <-refreshErr; rerr == nil {
		t.Fatal("failing refresh returned nil error")
	}
	select {
	case r := <-waiterDone:
		if r.err == nil {
			t.Fatalf("waiter got nil error and body %q after failed refresh; want error", r.body)
		}
		if r.body == "old" {
			t.Fatal("waiter returned stale old body after failed refresh")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiter did not finish after failed refresh")
	}
}

func TestExpositionCacheSingleFlightFirstScrape(t *testing.T) {
	reg := New()
	reg.RequestCompleted()
	c := NewExpositionCache(reg, time.Hour)

	started := make(chan struct{})
	release := make(chan struct{})
	var renders atomic.Int32
	c.render = func() []byte {
		n := renders.Add(1)
		if n == 1 {
			close(started)
			<-release
		}
		return []byte("body")
	}

	const callers = 8
	results := make(chan string, callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b, err := c.Render(context.Background())
			if err != nil {
				t.Errorf("Render: %v", err)
				return
			}
			results <- string(b)
		}()
	}
	<-started
	time.Sleep(20 * time.Millisecond) // let the other callers queue behind the in-flight refresh
	if got := renders.Load(); got != 1 {
		t.Fatalf("in-flight renders = %d, want 1", got)
	}
	close(release)
	wg.Wait()
	close(results)
	for b := range results {
		if b != "body" {
			t.Fatalf("caller got %q, want body", b)
		}
	}
	if got := renders.Load(); got != 1 {
		t.Fatalf("total renders = %d, want 1 (single-flight)", got)
	}
}

func TestExpositionCacheStaleWhileRevalidate(t *testing.T) {
	reg := New()
	c := NewExpositionCache(reg, time.Minute)
	now := time.Unix(2000, 0)
	c.now = func() time.Time { return now }

	var mode atomic.Int32 // 0 => "old", 1 => block then "new"
	started := make(chan struct{})
	release := make(chan struct{})
	var renders atomic.Int32
	c.render = func() []byte {
		renders.Add(1)
		if mode.Load() == 1 {
			close(started)
			<-release
			return []byte("new")
		}
		return []byte("old")
	}

	old, err := c.Render(t.Context())
	if err != nil || string(old) != "old" {
		t.Fatalf("prime Render = %q, %v", old, err)
	}
	now = now.Add(2 * time.Minute)

	mode.Store(1)
	refreshDone := make(chan string, 1)
	go func() {
		b, _ := c.Render(context.Background())
		refreshDone <- string(b)
	}()
	<-started

	// A concurrent scrape must not block on the in-flight refresh: it returns
	// the stale copy immediately.
	begin := time.Now()
	stale, err := c.Render(t.Context())
	if err != nil {
		t.Fatalf("stale Render: %v", err)
	}
	if elapsed := time.Since(begin); elapsed > 500*time.Millisecond {
		t.Fatalf("stale scrape blocked %v behind refresh", elapsed)
	}
	if string(stale) != "old" {
		t.Fatalf("stale body = %q, want old", stale)
	}
	if got := renders.Load(); got != 2 {
		t.Fatalf("renders while blocked = %d, want 2", got)
	}

	close(release)
	if got := <-refreshDone; got != "new" {
		t.Fatalf("refresh body = %q, want new", got)
	}
	fresh, err := c.Render(t.Context())
	if err != nil || string(fresh) != "new" {
		t.Fatalf("post-refresh Render = %q, %v", fresh, err)
	}
	if got := renders.Load(); got != 2 {
		t.Fatalf("renders after refresh = %d, want 2", got)
	}
}

func TestExpositionCacheFirstScrapeHonoursContext(t *testing.T) {
	reg := New()
	c := NewExpositionCache(reg, time.Hour)
	started := make(chan struct{})
	release := make(chan struct{})
	var renders atomic.Int32
	c.render = func() []byte {
		if renders.Add(1) == 1 {
			close(started)
			<-release
		}
		return []byte("body")
	}

	go func() {
		_, _ = c.Render(context.Background())
	}()
	<-started

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := c.Render(ctx); err == nil {
		t.Fatal("Render waiting on first refresh ignored ctx cancellation")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Render waited %v after ctx timeout", elapsed)
	}
	close(release)
}

func TestMetricsHandlerPathsMethodsAndContentType(t *testing.T) {
	reg := New()
	reg.RequestCompleted()
	c := NewExpositionCache(reg, time.Minute)
	h := NewMetricsHandler(c)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != prometheusContentType {
		t.Errorf("Content-Type = %q, want %q", ct, prometheusContentType)
	}
	if !strings.Contains(rec.Body.String(), "voicegod_requests_completed_total 1") {
		t.Errorf("body missing counter: %s", rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("HEAD /metrics = %d, want 200", rec.Code)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("HEAD body len = %d, want 0", rec.Body.Len())
	}
	if ct := rec.Header().Get("Content-Type"); ct != prometheusContentType {
		t.Errorf("HEAD Content-Type = %q", ct)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/metrics", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /metrics = %d, want 405", rec.Code)
	}
	if got := rec.Header().Get("Allow"); got != "GET, HEAD" {
		t.Errorf("Allow = %q, want GET, HEAD", got)
	}

	for _, path := range []string{"/", "/debug/pprof/", "/metrics/", "/healthz"} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, rec.Code)
		}
	}
}

type zeroAllocResponseWriter struct {
	header http.Header
	status int
	n      int
}

func (w *zeroAllocResponseWriter) Header() http.Header         { return w.header }
func (w *zeroAllocResponseWriter) WriteHeader(status int)      { w.status = status }
func (w *zeroAllocResponseWriter) Write(p []byte) (int, error) { w.n += len(p); return len(p), nil }

func TestMetricsHandlerCachedScrapeZeroAllocs(t *testing.T) {
	reg := New()
	reg.RequestCompleted()
	c := NewExpositionCache(reg, time.Hour)
	if _, err := c.Render(t.Context()); err != nil {
		t.Fatal(err)
	}
	h := NewMetricsHandler(c)
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := &zeroAllocResponseWriter{header: http.Header{"Content-Type": nil}}

	allocs := testing.AllocsPerRun(500, func() {
		h.ServeHTTP(w, req)
	})
	if allocs != 0 {
		t.Fatalf("cached scrape allocs/op = %v, want 0", allocs)
	}
	if w.status != http.StatusOK || w.n == 0 {
		t.Fatalf("writer status=%d n=%d", w.status, w.n)
	}
}

func TestExpositionCacheConcurrentScrapesRace(t *testing.T) {
	reg := New()
	reg.SetBuildInfo("v-test")
	c := NewExpositionCache(reg, time.Millisecond)
	h := NewMetricsHandler(c)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					reg.RequestCompleted()
					reg.PauseTransition(true)
					reg.PauseTransition(false)
					rec := httptest.NewRecorder()
					h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
					if rec.Code != http.StatusOK {
						t.Errorf("scrape status = %d", rec.Code)
						return
					}
				}
			}
		}()
	}
	time.Sleep(30 * time.Millisecond)
	close(stop)
	wg.Wait()

	s := reg.Snapshot()
	if s.PauseActive != 0 {
		t.Errorf("PauseActive = %d, want 0 after balanced transitions", s.PauseActive)
	}
	if s.PauseTotal.Pause != s.PauseTotal.Resume || s.PauseTotal.Pause == 0 {
		t.Errorf("PauseTotal = %+v, want balanced non-zero", s.PauseTotal)
	}
}
