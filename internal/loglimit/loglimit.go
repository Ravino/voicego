// Package loglimit bounds repeated DEBUG log lines by key.
//
// The limiter emits the first occurrence of a key per interval and counts the
// occurrences suppressed in between. On the next allowed occurrence it emits
// the line with a "suppressed=<n>" field when n > 0, so operators keep the
// information about how noisy a site was without flooding the journal.
//
// The key table is bounded (256 entries; oldest entries are evicted) and the
// debug-disabled path performs no lock, no allocation and no map access.
package loglimit

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// DefaultInterval is the default per-key suppression interval.
const DefaultInterval = 60 * time.Second

// defaultMaxKeys bounds the limiter's key table.
const defaultMaxKeys = 256

type entry struct {
	last       time.Time
	suppressed uint64
}

// Limiter is a bounded per-key debug log limiter. Safe for concurrent use.
type Limiter struct {
	interval time.Duration
	maxKeys  int
	now      func() time.Time

	mu      sync.Mutex
	entries map[string]entry
}

// New constructs a Limiter with the given per-key interval (<= 0 selects
// DefaultInterval) and a bounded key table.
func New(interval time.Duration) *Limiter {
	if interval <= 0 {
		interval = DefaultInterval
	}
	return &Limiter{
		interval: interval,
		maxKeys:  defaultMaxKeys,
		now:      time.Now,
		entries:  make(map[string]entry),
	}
}

// Debug emits msg through logger at DEBUG level unless key was already emitted
// within the current interval. A nil limiter still logs once per call; a nil
// logger or a logger with DEBUG disabled returns immediately without locking
// or allocating.
func (l *Limiter) Debug(logger *slog.Logger, key, msg string, args ...any) {
	if logger == nil {
		return
	}
	if !logger.Enabled(context.Background(), slog.LevelDebug) {
		return
	}
	if l == nil {
		logger.Debug(msg, args...)
		return
	}

	now := l.now()
	l.mu.Lock()
	if l.entries == nil {
		l.entries = make(map[string]entry)
	}
	e, ok := l.entries[key]
	if ok && now.Sub(e.last) < l.interval {
		e.suppressed++
		l.entries[key] = e
		l.mu.Unlock()
		return
	}
	suppressed := uint64(0)
	if ok {
		suppressed = e.suppressed
	} else if len(l.entries) >= l.maxKeys {
		l.evictOldestLocked()
	}
	l.entries[key] = entry{last: now}
	l.mu.Unlock()

	if suppressed == 0 {
		logger.Debug(msg, args...)
		return
	}
	all := make([]any, 0, len(args)+2)
	all = append(all, args...)
	all = append(all, "suppressed", suppressed)
	logger.Debug(msg, all...)
}

func (l *Limiter) evictOldestLocked() {
	var (
		oldestKey  string
		oldestTime time.Time
		found      bool
	)
	for k, e := range l.entries {
		if !found || e.last.Before(oldestTime) {
			oldestKey, oldestTime, found = k, e.last, true
		}
	}
	if found {
		delete(l.entries, oldestKey)
	}
}
