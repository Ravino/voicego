package loglimit

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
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

func newDebugLogger(buf *syncBuffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func TestLimiterFirstSuppressAndSummary(t *testing.T) {
	buf := &syncBuffer{}
	logger := newDebugLogger(buf)
	l := New(time.Minute)
	now := time.Unix(5000, 0)
	l.now = func() time.Time { return now }

	l.Debug(logger, "catalog", "voice fallback", "engine", "rhvoice")
	l.Debug(logger, "catalog", "voice fallback", "engine", "rhvoice")
	l.Debug(logger, "catalog", "voice fallback", "engine", "rhvoice")
	out := buf.String()
	if got := strings.Count(out, "voice fallback"); got != 1 {
		t.Fatalf("emitted lines within interval = %d, want 1:\n%s", got, out)
	}
	if strings.Contains(out, "suppressed=") {
		t.Fatalf("first line unexpectedly has suppressed field:\n%s", out)
	}

	now = now.Add(61 * time.Second)
	l.Debug(logger, "catalog", "voice fallback", "engine", "rhvoice")
	out = buf.String()
	if got := strings.Count(out, "voice fallback"); got != 2 {
		t.Fatalf("emitted lines after interval = %d, want 2:\n%s", got, out)
	}
	if !strings.Contains(out, "suppressed=2") {
		t.Errorf("summary line missing suppressed=2:\n%s", out)
	}
}

func TestLimiterPerKeyAndBoundedKeys(t *testing.T) {
	buf := &syncBuffer{}
	logger := newDebugLogger(buf)
	l := New(time.Minute)
	l.maxKeys = 4
	now := time.Unix(6000, 0)
	l.now = func() time.Time { return now }

	for i := 0; i < 20; i++ {
		key := "k" + string(rune('a'+i))
		l.Debug(logger, key, "distinct-line", "i", i)
	}
	l.mu.Lock()
	n := len(l.entries)
	l.mu.Unlock()
	if n > 4 {
		t.Fatalf("entries = %d, want <= 4 (bounded)", n)
	}
	if got := strings.Count(buf.String(), "distinct-line"); got != 20 {
		t.Errorf("first occurrences emitted = %d, want 20", got)
	}
}

func TestLimiterDisabledDebugNoWork(t *testing.T) {
	// INFO-level logger must not populate entries or emit anything.
	buf := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	l := New(time.Minute)
	for i := 0; i < 5; i++ {
		l.Debug(logger, "noisy", "should not appear")
	}
	if buf.String() != "" {
		t.Fatalf("info logger emitted debug output: %s", buf.String())
	}
	l.mu.Lock()
	n := len(l.entries)
	l.mu.Unlock()
	if n != 0 {
		t.Fatalf("entry table populated with DEBUG disabled: %d", n)
	}
}

func TestLimiterNilAndConcurrent(t *testing.T) {
	var nilL *Limiter
	buf := &syncBuffer{}
	logger := newDebugLogger(buf)
	nilL.Debug(logger, "k", "nil limiter line")
	nilL.Debug(nil, "k", "nil logger line")
	if !strings.Contains(buf.String(), "nil limiter line") {
		t.Fatalf("nil limiter did not log: %s", buf.String())
	}

	l := New(time.Millisecond)
	concurrentLogger := slog.New(slog.NewTextHandler(&syncBuffer{}, nil))
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				l.Debug(concurrentLogger, "shared", "line", "j", j)
				l.Debug(concurrentLogger, "other", "line2")
			}
		}()
	}
	wg.Wait()
}

func TestLimiterNoAllocWhenDisabledLevel(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(&discardWriter{}, &slog.HandlerOptions{Level: slog.LevelInfo}))
	l := New(time.Minute)
	args := []any{"engine", "x"}
	allocs := testing.AllocsPerRun(200, func() {
		l.Debug(logger, "k", "msg", args...)
	})
	if allocs != 0 {
		t.Fatalf("disabled-debug limiter allocs/op = %v, want 0", allocs)
	}
}

type discardWriter struct{}

func (*discardWriter) Write(p []byte) (int, error) { return len(p), nil }
