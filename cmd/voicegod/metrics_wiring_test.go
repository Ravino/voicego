package main

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"voicego/internal/metrics"
)

// lineBuffer is a goroutine-safe io.Writer for reporter log assertions.
type lineBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lineBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lineBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestNewDebugMuxServesMetrics(t *testing.T) {
	reg := metrics.New()
	reg.RequestCompleted()
	cache := metrics.NewExpositionCache(reg, 0)
	mux := newDebugMux(metrics.NewMetricsHandler(cache), nil)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/plain") {
		t.Errorf("Content-Type = %q, want Prometheus text", ct)
	}
	if body := rec.Body.String(); !strings.Contains(body, "voicegod_requests_completed_total 1") {
		t.Errorf("GET /metrics body missing counter: %s", body)
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("HEAD /metrics status = %d, want 200", rec.Code)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("HEAD /metrics body length = %d, want 0", rec.Body.Len())
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/pprof/", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("GET /debug/pprof/ status = %d, want 200", rec.Code)
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/wedge", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("GET /debug/wedge with nil handler status = %d, want 404", rec.Code)
	}

	var called bool
	mux = newDebugMux(metrics.NewMetricsHandler(cache), func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusNoContent)
	})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/wedge", nil))
	if rec.Code != http.StatusNoContent || !called {
		t.Errorf("/debug/wedge status=%d called=%t, want 204/true", rec.Code, called)
	}
}

func TestStartMetricsReporterLifecycle(t *testing.T) {
	buf := &lineBuffer{}
	logger := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	reg := metrics.New()

	disabled := startMetricsReporter(reg, logger, 0)
	if disabled != nil {
		t.Fatal("startMetricsReporter(interval=0) returned non-nil")
	}
	if got := buf.String(); got != "" {
		t.Errorf("disabled reporter logged: %s", got)
	}
	disabled.stop(context.Background()) // nil-safe

	rep := startMetricsReporter(reg, logger, 5*time.Millisecond)
	if rep == nil {
		t.Fatal("startMetricsReporter returned nil for positive interval")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(buf.String(), `msg="metrics snapshot"`) {
		time.Sleep(2 * time.Millisecond)
	}
	if !strings.Contains(buf.String(), `msg="metrics snapshot"`) {
		t.Fatal("reporter emitted no periodic snapshot")
	}

	reg.RequestCompleted()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	rep.stop(ctx)
	rep.stop(ctx) // idempotent

	out := buf.String()
	if got := strings.Count(out, `msg="metrics snapshot"`); got < 2 {
		t.Errorf("snapshot lines = %d, want >= 2 (periodic + final):\n%s", got, out)
	}
	last := out[strings.LastIndex(out, "metrics snapshot"):]
	if !strings.Contains(last, "requests_completed_total=1") {
		t.Errorf("final snapshot missing updated counter: %s", last)
	}
}

// gatedHandler lets the first log record through (the reporter-start line) and
// blocks every later record until block is closed, modelling a stalled slog
// writer on the final snapshot.
type gatedHandler struct {
	calls atomic.Int32
	block chan struct{}
}

func (h *gatedHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *gatedHandler) Handle(context.Context, slog.Record) error {
	if h.calls.Add(1) == 1 {
		return nil
	}
	<-h.block
	return nil
}

func (h *gatedHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *gatedHandler) WithGroup(string) slog.Handler      { return h }

func TestMetricsReporterStopBoundedByContext(t *testing.T) {
	h := &gatedHandler{block: make(chan struct{})}
	logger := slog.New(h)
	reg := metrics.New()

	rep := startMetricsReporter(reg, logger, time.Hour)
	if rep == nil {
		t.Fatal("startMetricsReporter returned nil")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	rep.stop(ctx)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("stop waited %v with a blocked writer, want bounded by ctx", elapsed)
	}

	close(h.block)
	select {
	case <-rep.done:
	case <-time.After(time.Second):
		t.Fatal("reporter goroutine did not exit after writer unblocked")
	}
}
