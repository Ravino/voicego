package obshttp

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestStartBindsSynchronouslyAndLogsActualAddr(t *testing.T) {
	buf := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	})

	ep, err := Start(t.Context(), Options{
		Name:         "pprof",
		Addr:         "127.0.0.1:0",
		Handler:      handler,
		WriteTimeout: 0,
		Logger:       logger,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	addr := ep.Addr()
	if addr == "" || strings.HasSuffix(addr, ":0") {
		t.Fatalf("Addr() = %q, want resolved non-zero port", addr)
	}
	if !strings.Contains(buf.String(), `msg="voicegod: pprof listening"`) {
		t.Errorf("missing listening log: %s", buf.String())
	}
	if !strings.Contains(buf.String(), "addr="+addr) {
		t.Errorf("listening log lacks actual addr %s: %s", addr, buf.String())
	}

	resp, err := http.Get("http://" + addr + "/")
	if err != nil {
		t.Fatalf("GET endpoint: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Fatalf("GET = %d %q, want 200 ok", resp.StatusCode, body)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := ep.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := ep.Shutdown(ctx); err != nil {
		t.Fatalf("second Shutdown = %v, want idempotent nil", err)
	}

	// The port must be released so a fresh bind on the same address succeeds.
	ep2, err := Start(t.Context(), Options{Name: "metrics", Addr: addr, Handler: handler})
	if err != nil {
		t.Fatalf("rebind after shutdown failed: %v", err)
	}
	if err := ep2.Shutdown(ctx); err != nil {
		t.Fatalf("ep2 Shutdown: %v", err)
	}
}

func TestStartRepeatedOnReusedPortNeverLogsFalseListening(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	first, err := Start(t.Context(), Options{Name: "pprof", Addr: "127.0.0.1:0", Handler: http.NotFoundHandler(), Logger: logger})
	if err != nil {
		t.Fatalf("first Start: %v", err)
	}
	addr := first.Addr()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := first.Shutdown(ctx); err != nil {
		t.Fatalf("first Shutdown: %v", err)
	}
	for i := 0; i < 20; i++ {
		buf := &syncBuffer{}
		l := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
		ep, err := Start(t.Context(), Options{Name: "pprof", Addr: addr, Handler: http.NotFoundHandler(), Logger: l})
		if err != nil {
			t.Fatalf("iteration %d: Start on reused address %s: %v", i, addr, err)
		}
		if !strings.Contains(buf.String(), "addr="+addr) {
			t.Fatalf("iteration %d: listening log missing actual addr %s: %s", i, addr, buf.String())
		}
		if err := ep.Shutdown(ctx); err != nil {
			t.Fatalf("iteration %d: Shutdown: %v", i, err)
		}
	}
}

func TestStartBindConflictReturnsSynchronously(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	addr := ln.Addr().String()

	buf := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ep, err := Start(t.Context(), Options{
		Name:    "pprof",
		Addr:    addr,
		Handler: http.NotFoundHandler(),
		Logger:  logger,
	})
	if err == nil {
		_ = ep.Shutdown(context.Background())
		t.Fatal("Start succeeded on a busy address, want bind error")
	}
	if !strings.Contains(err.Error(), "listen") {
		t.Errorf("error = %v, want listen context", err)
	}
	if strings.Contains(buf.String(), "listening") {
		t.Errorf("logged listening despite bind failure: %s", buf.String())
	}
}

func TestStartRejectsMissingInputs(t *testing.T) {
	if _, err := Start(t.Context(), Options{Addr: "127.0.0.1:0"}); err == nil {
		t.Error("Start with nil handler succeeded")
	}
	if _, err := Start(t.Context(), Options{Handler: http.NotFoundHandler()}); err == nil {
		t.Error("Start with empty addr succeeded")
	}
	var nilEp *Endpoint
	if nilEp.Addr() != "" {
		t.Error("nil Endpoint.Addr non-empty")
	}
	if err := nilEp.Shutdown(context.Background()); err != nil {
		t.Errorf("nil Endpoint.Shutdown = %v", err)
	}
}

func TestShutdownConcurrentCallersWaitAndShareResult(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce sync.Once
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enteredOnce.Do(func() { close(entered) })
		<-release
		_, _ = io.WriteString(w, "ok")
	})
	ep, err := Start(t.Context(), Options{
		Name:    "metrics",
		Addr:    "127.0.0.1:0",
		Handler: handler,
	})
	if err != nil {
		t.Fatal(err)
	}
	addr := ep.Addr()

	scrapeDone := make(chan error, 1)
	go func() {
		resp, gerr := http.Get("http://" + addr + "/metrics")
		if gerr != nil {
			scrapeDone <- gerr
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			scrapeDone <- errors.New("unexpected scrape status")
			return
		}
		scrapeDone <- nil
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("scrape never reached handler")
	}

	const callers = 4
	results := make(chan error, callers)
	for i := 0; i < callers; i++ {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			results <- ep.Shutdown(ctx)
		}()
	}
	// Extra concurrent scrapes while shutdown is in progress must not race.
	var scrapeWG sync.WaitGroup
	for i := 0; i < 8; i++ {
		scrapeWG.Add(1)
		go func() {
			defer scrapeWG.Done()
			resp, gerr := http.Get("http://" + addr + "/metrics")
			if gerr == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
		}()
	}

	// No Shutdown caller may return while the in-flight handler is draining.
	select {
	case rerr := <-results:
		t.Fatalf("concurrent Shutdown returned %v before handlers drained", rerr)
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	for i := 0; i < callers; i++ {
		select {
		case rerr := <-results:
			if rerr != nil {
				t.Errorf("concurrent Shutdown %d = %v, want nil", i, rerr)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("Shutdown caller %d did not finish after handler release", i)
		}
	}
	scrapeWG.Wait()
	if err := <-scrapeDone; err != nil {
		t.Fatalf("in-flight scrape: %v", err)
	}
	select {
	case <-ep.done:
	default:
		t.Fatal("server done channel not closed when Shutdown callers returned")
	}
	if err := ep.Shutdown(context.Background()); err != nil {
		t.Fatalf("post-shutdown idempotent call = %v, want nil", err)
	}
}

func TestShutdownConcurrentCallerHonoursItsContext(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce sync.Once
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enteredOnce.Do(func() { close(entered) })
		<-release
		_, _ = io.WriteString(w, "ok")
	})
	ep, err := Start(t.Context(), Options{Name: "metrics", Addr: "127.0.0.1:0", Handler: handler})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		resp, gerr := http.Get("http://" + ep.Addr() + "/metrics")
		if gerr == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("scrape never reached handler")
	}

	firstDone := make(chan error, 1)
	go func() { firstDone <- ep.Shutdown(context.Background()) }()
	time.Sleep(20 * time.Millisecond)

	shortCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if rerr := ep.Shutdown(shortCtx); !errors.Is(rerr, context.DeadlineExceeded) {
		t.Fatalf("concurrent Shutdown with short ctx = %v, want DeadlineExceeded", rerr)
	}

	close(release)
	select {
	case rerr := <-firstDone:
		if rerr != nil {
			t.Fatalf("first Shutdown = %v, want nil", rerr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first Shutdown did not finish after handler release")
	}
	if rerr := ep.Shutdown(context.Background()); rerr != nil {
		t.Fatalf("later Shutdown = %v, want cached nil", rerr)
	}
}

func TestShutdownForceClosesWithExpiredContext(t *testing.T) {
	ep, err := Start(t.Context(), Options{
		Name:    "metrics",
		Addr:    "127.0.0.1:0",
		Handler: http.NotFoundHandler(),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := ep.Shutdown(ctx); err == nil {
		t.Fatal("Shutdown with canceled ctx = nil, want error")
	}
	// A second call is idempotent and reports the same result.
	if err := ep.Shutdown(context.Background()); err == nil {
		t.Fatal("second Shutdown = nil, want cached error")
	}
}
