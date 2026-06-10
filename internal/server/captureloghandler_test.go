package server

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// captureLogHandler is a minimal slog.Handler that records every Handle
// call into a thread-safe slice. Tests use it to assert that a specific
// log line (level + message + attrs) was emitted by production code
// without needing to grep stdout.
//
// WithAttrs returns a child handler whose Handle still appends to the
// SAME backing slice held by the root, so a test that calls waitFor on
// the root handler sees records from every With()-derived child too.
// session.run does `s.logger = s.logger.With(...)` for client-id
// binding (session.go:257), so the queue-full WARN line is emitted via
// a With()-derived handler — we need to capture it.
type captureLogHandler struct {
	store *captureStore
	attrs []slog.Attr
}

type captureStore struct {
	mu      sync.Mutex
	cond    *sync.Cond
	records []captureRecord
}

type captureRecord struct {
	level slog.Level
	msg   string
	attrs map[string]any
}

func newCaptureLogHandler() *captureLogHandler {
	s := &captureStore{}
	s.cond = sync.NewCond(&s.mu)
	return &captureLogHandler{store: s}
}

func (h *captureLogHandler) Enabled(_ context.Context, _ slog.Level) bool { return true }

func (h *captureLogHandler) Handle(_ context.Context, r slog.Record) error {
	rec := captureRecord{level: r.Level, msg: r.Message, attrs: map[string]any{}}
	for _, a := range h.attrs {
		rec.attrs[a.Key] = a.Value.Any()
	}
	r.Attrs(func(a slog.Attr) bool {
		rec.attrs[a.Key] = a.Value.Any()
		return true
	})
	h.store.mu.Lock()
	h.store.records = append(h.store.records, rec)
	h.store.cond.Broadcast()
	h.store.mu.Unlock()
	return nil
}

func (h *captureLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &captureLogHandler{
		store: h.store,
		attrs: append(append([]slog.Attr(nil), h.attrs...), attrs...),
	}
}

func (h *captureLogHandler) WithGroup(_ string) slog.Handler { return h }

// waitFor blocks until a record matching `match` lands, or `timeout`
// elapses. Returns the matching record + true on hit, zero + false on
// timeout.
func (h *captureLogHandler) waitFor(timeout time.Duration, match func(captureRecord) bool) (captureRecord, bool) {
	deadline := time.Now().Add(timeout)
	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	scanned := 0
	for {
		for i := scanned; i < len(h.store.records); i++ {
			if match(h.store.records[i]) {
				return h.store.records[i], true
			}
		}
		scanned = len(h.store.records)
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return captureRecord{}, false
		}
		// sync.Cond doesn't take a deadline; spawn a one-shot waker.
		stop := make(chan struct{})
		go func() {
			select {
			case <-time.After(remaining):
				h.store.mu.Lock()
				h.store.cond.Broadcast()
				h.store.mu.Unlock()
			case <-stop:
			}
		}()
		h.store.cond.Wait()
		close(stop)
	}
}

// snapshot returns a copy of every record captured so far (for failure
// diagnostics — never assert against this directly, prefer waitFor).
func (h *captureLogHandler) snapshot() []captureRecord {
	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	out := make([]captureRecord, len(h.store.records))
	copy(out, h.store.records)
	return out
}
