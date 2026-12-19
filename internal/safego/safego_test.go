package safego

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

// lockedBuffer lets concurrent test goroutines read the slog output under -race.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestRecoverLogsStackAndRunsHandler(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	before := Panics()
	var got any
	func() {
		defer Recover(log, "unit", func(v any) { got = v })
		panic("boom")
	}()
	if got != "boom" {
		t.Fatalf("handler value = %v", got)
	}
	if Panics() != before+1 {
		t.Fatalf("panic counter did not advance")
	}
	out := buf.String()
	if !strings.Contains(out, "panic contained") || !strings.Contains(out, "TestRecoverLogsStackAndRunsHandler") {
		t.Fatalf("log lacks message or stack: %s", out)
	}
}

func TestRecoverSurvivesPanickingHandler(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	func() {
		defer Recover(log, "unit", func(any) { panic("again") })
		panic("first")
	}()
}

func TestRecoverNoPanicIsNoop(t *testing.T) {
	called := false
	func() {
		defer Recover(nil, "unit", func(any) { called = true })
	}()
	if called {
		t.Fatal("handler ran without a panic")
	}
}

func TestGoRecoversPanicAndReports(t *testing.T) {
	buf := &lockedBuffer{}
	log := slog.New(slog.NewTextHandler(buf, nil))
	before := Panics()
	done := make(chan struct{})
	Go(log, "safego.go", func() {
		defer close(done)
		panic("goroutine boom")
	})
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Go fn did not run")
	}
	// Panics() increments before log.Error writes; the goroutine's own deferred
	// close(done) also runs before Recover logs. Poll until the log line lands.
	deadline := time.Now().Add(2 * time.Second)
	var out string
	for {
		out = buf.String()
		if strings.Contains(out, "panic contained") && strings.Contains(out, "safego.go") &&
			strings.Contains(out, "goroutine boom") && Panics() > before {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Go panic log missing fields: %s (panics %d, want > %d)", out, Panics(), before)
		}
		time.Sleep(time.Millisecond)
	}
	if Panics() != before+1 {
		t.Fatalf("Panics() = %d, want %d", Panics(), before+1)
	}
}

func TestGoRunsNormalFunction(t *testing.T) {
	done := make(chan struct{})
	before := Panics()
	Go(nil, "safego.go.normal", func() { close(done) })
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("normal Go fn did not run")
	}
	if Panics() != before {
		t.Fatalf("Panics() advanced on a normal Go fn")
	}
}
