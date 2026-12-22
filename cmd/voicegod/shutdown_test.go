package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"
)

func TestPhaseDeadline(t *testing.T) {
	now := time.Now()
	deadlineOf := func(t *testing.T, ctx context.Context) time.Time {
		t.Helper()
		dl, ok := ctx.Deadline()
		if !ok {
			t.Fatal("context has no deadline")
		}
		return dl
	}

	t.Run("no parent deadline uses budget", func(t *testing.T) {
		ctx, cancel := phaseDeadline(context.Background(), now, 100*time.Millisecond, time.Hour)
		defer cancel()
		if got, want := deadlineOf(t, ctx), now.Add(100*time.Millisecond); !got.Equal(want) {
			t.Errorf("deadline = %v, want %v", got, want)
		}
	})

	t.Run("budget smaller than parent", func(t *testing.T) {
		parent, pcancel := context.WithDeadline(context.Background(), now.Add(500*time.Millisecond))
		defer pcancel()
		ctx, cancel := phaseDeadline(parent, now, 100*time.Millisecond, 0)
		defer cancel()
		if got, want := deadlineOf(t, ctx), now.Add(100*time.Millisecond); !got.Equal(want) {
			t.Errorf("deadline = %v, want %v", got, want)
		}
	})

	t.Run("parent earlier than budget", func(t *testing.T) {
		parent, pcancel := context.WithDeadline(context.Background(), now.Add(50*time.Millisecond))
		defer pcancel()
		ctx, cancel := phaseDeadline(parent, now, 100*time.Millisecond, 0)
		defer cancel()
		if got, want := deadlineOf(t, ctx), now.Add(50*time.Millisecond); !got.Equal(want) {
			t.Errorf("deadline = %v, want parent %v", got, want)
		}
	})

	t.Run("future reserves cap the phase", func(t *testing.T) {
		parent, pcancel := context.WithDeadline(context.Background(), now.Add(500*time.Millisecond))
		defer pcancel()
		ctx, cancel := phaseDeadline(parent, now, 400*time.Millisecond, 200*time.Millisecond)
		defer cancel()
		if got, want := deadlineOf(t, ctx), now.Add(300*time.Millisecond); !got.Equal(want) {
			t.Errorf("deadline = %v, want reserved %v", got, want)
		}
	})

	t.Run("non-positive budget is expired", func(t *testing.T) {
		parent, pcancel := context.WithDeadline(context.Background(), now.Add(500*time.Millisecond))
		defer pcancel()
		ctx, cancel := phaseDeadline(parent, now, 0, 0)
		defer cancel()
		if err := ctx.Err(); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("ctx.Err() = %v, want DeadlineExceeded", err)
		}
		ctx2, cancel2 := phaseDeadline(context.Background(), now, -time.Second, 0)
		defer cancel2()
		if err := ctx2.Err(); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("negative budget ctx.Err() = %v, want DeadlineExceeded", err)
		}
	})

	t.Run("expired parent stays expired", func(t *testing.T) {
		parent, pcancel := context.WithDeadline(context.Background(), now.Add(-time.Second))
		defer pcancel()
		ctx, cancel := phaseDeadline(parent, now, time.Second, 0)
		defer cancel()
		if err := ctx.Err(); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("ctx.Err() = %v, want DeadlineExceeded", err)
		}
	})

	t.Run("nil parent is background", func(t *testing.T) {
		ctx, cancel := phaseDeadline(nil, now, 40*time.Millisecond, 0) //nolint:staticcheck // nil parent is an explicit contract case
		defer cancel()
		if got, want := deadlineOf(t, ctx), now.Add(40*time.Millisecond); !got.Equal(want) {
			t.Errorf("deadline = %v, want %v", got, want)
		}
	})
}

func TestShutdownAllOrdering(t *testing.T) {
	var mu sync.Mutex
	var order []string
	record := func(name string) func() error {
		return func() error {
			mu.Lock()
			order = append(order, name)
			mu.Unlock()
			return nil
		}
	}
	act := shutdownActions{
		stopAccepting:      func(context.Context) error { return record("0_stop_accepting")() },
		drainSessions:      func(context.Context) error { return record("1_session_drain")() },
		shutdownSessions:   func(context.Context) error { return record("1_shutdown_sessions")() },
		drainDispatcher:    func(context.Context) error { return record("2_dispatcher_drain")() },
		shutdownDispatcher: func(context.Context) error { return record("2_shutdown_dispatcher")() },
		shutdownEngines:    func(context.Context) error { return record("3_engine_shutdown")() },
		closeSinks:         func(context.Context) error { return record("4_sink_close")() },
		stopAux:            func(context.Context) error { return record("5_auxiliary")() },
	}
	start := time.Now()
	ok := shutdownAll(context.Background(), 2*time.Second, slog.New(slog.DiscardHandler), act)
	if !ok {
		t.Fatal("shutdownAll returned ok=false for error-free actions")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Errorf("ordering test took %s, want fast", elapsed)
	}
	want := []string{
		"0_stop_accepting",
		"1_session_drain",
		"1_shutdown_sessions",
		"2_dispatcher_drain",
		"2_shutdown_dispatcher",
		"3_engine_shutdown",
		"4_sink_close",
		"5_auxiliary",
	}
	if len(order) != len(want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("order = %v, want %v", order, want)
		}
	}
}

func TestShutdownAllExpiredCtxStillInitiatesAll(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	cancel() // already expired at entry
	seen := make(map[string]bool)
	var mu sync.Mutex
	note := func(name string, ctx context.Context) error {
		mu.Lock()
		seen[name] = true
		mu.Unlock()
		if ctx != nil && ctx.Err() == nil {
			t.Errorf("phase %s received a live ctx after caller expiry", name)
		}
		return nil
	}
	act := shutdownActions{
		stopAccepting:      func(context.Context) error { return note("0_stop_accepting", nil) },
		drainSessions:      func(c context.Context) error { return note("1_session_drain", c) },
		drainDispatcher:    func(c context.Context) error { return note("2_dispatcher_drain", c) },
		shutdownDispatcher: func(c context.Context) error { return note("2_shutdown_dispatcher", c) },
		shutdownEngines:    func(c context.Context) error { return note("3_engine_shutdown", c) },
		closeSinks:         func(c context.Context) error { return note("4_sink_close", c) },
		stopAux:            func(c context.Context) error { return note("5_auxiliary", c) },
	}
	start := time.Now()
	_ = shutdownAll(parent, 5*time.Second, slog.New(slog.DiscardHandler), act)
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Errorf("expired-ctx shutdownAll took %s, want immediate", elapsed)
	}
	for _, name := range []string{
		"0_stop_accepting", "1_session_drain", "2_dispatcher_drain",
		"2_shutdown_dispatcher", "3_engine_shutdown", "4_sink_close", "5_auxiliary",
	} {
		if !seen[name] {
			t.Errorf("phase %s was not attempted with expired caller ctx", name)
		}
	}
}

func TestShutdownAllBoundedByGrace(t *testing.T) {
	const grace = 250 * time.Millisecond
	var mu sync.Mutex
	seen := make(map[string]bool)
	sinkStarted := make(chan struct{}, 1)
	block := func(name string, signal chan struct{}) func(context.Context) error {
		return func(ctx context.Context) error {
			mu.Lock()
			seen[name] = true
			mu.Unlock()
			if signal != nil {
				select {
				case signal <- struct{}{}:
				default:
				}
			}
			<-ctx.Done()
			return ctx.Err()
		}
	}
	act := shutdownActions{
		stopAccepting: func(context.Context) error {
			mu.Lock()
			seen["0_stop_accepting"] = true
			mu.Unlock()
			return nil
		},
		drainSessions:   block("1_session_drain", nil),
		drainDispatcher: block("2_dispatcher_drain", nil),
		shutdownEngines: block("3_engine_shutdown", nil),
		closeSinks:      block("4_sink_close", sinkStarted),
		stopAux:         block("5_auxiliary", nil),
	}
	start := time.Now()
	ok := shutdownAll(context.Background(), grace, slog.New(slog.DiscardHandler), act)
	elapsed := time.Since(start)
	if elapsed > grace+250*time.Millisecond {
		t.Errorf("shutdownAll took %s, want <= grace+250ms (%s)", elapsed, grace+250*time.Millisecond)
	}
	if elapsed < grace/2 {
		t.Errorf("shutdownAll returned too early at %s (phases should have waited on ctx)", elapsed)
	}
	// Deadline exhaustion during an intentional stop is expected (WARN, exit 0):
	// every phase still attempted its bounded teardown.
	if !ok {
		t.Error("shutdownAll reported ok=false for deadline-only phase expiry")
	}
	select {
	case <-sinkStarted:
	default:
		t.Error("sink close phase was never attempted")
	}
	for _, name := range []string{
		"0_stop_accepting", "1_session_drain", "2_dispatcher_drain",
		"3_engine_shutdown", "4_sink_close", "5_auxiliary",
	} {
		if !seen[name] {
			t.Errorf("phase %s was not attempted", name)
		}
	}
}

func TestShutdownAllDistinguishesDeadlineFromRealError(t *testing.T) {
	t.Run("sink close error fails", func(t *testing.T) {
		sinkErr := errors.New("sink close: I/O error")
		act := shutdownActions{
			closeSinks: func(context.Context) error { return sinkErr },
		}
		ok := shutdownAll(context.Background(), 200*time.Millisecond, slog.New(slog.DiscardHandler), act)
		if ok {
			t.Fatal("shutdownAll reported ok=true for a real sink close error")
		}
	})

	t.Run("joined deadline and real error fails", func(t *testing.T) {
		sinkErr := errors.New("engine shutdown: protocol failure")
		act := shutdownActions{
			drainSessions: func(ctx context.Context) error {
				<-ctx.Done()
				return ctx.Err()
			},
			shutdownEngines: func(context.Context) error {
				return errors.Join(fmt.Errorf("wrap: %w", context.DeadlineExceeded), sinkErr)
			},
		}
		ok := shutdownAll(context.Background(), 100*time.Millisecond, slog.New(slog.DiscardHandler), act)
		if ok {
			t.Fatal("shutdownAll reported ok=true for a joined deadline+real error")
		}
	})

	t.Run("context canceled is budget exhaustion", func(t *testing.T) {
		act := shutdownActions{
			drainDispatcher: func(ctx context.Context) error { return ctx.Err() },
		}
		ok := shutdownAll(context.Background(), 0, slog.New(slog.DiscardHandler), act)
		if !ok {
			t.Fatal("shutdownAll reported ok=false for zero-grace deadline exhaustion")
		}
	})
}

func TestShutdownAllGraceZeroNoSessionsExitsClean(t *testing.T) {
	// Mirrors the real phases with zero sessions: DrainSessions returns nil
	// with no sessions, dispatcher/supervisor return already-expired context
	// errors. Everything is synchronous initiation; no real teardown error.
	act := shutdownActions{
		drainSessions:   func(ctx context.Context) error { return ctx.Err() },
		drainDispatcher: func(ctx context.Context) error { return ctx.Err() },
		shutdownEngines: func(ctx context.Context) error { return ctx.Err() },
		closeSinks:      func(context.Context) error { return nil },
		stopAux:         func(ctx context.Context) error { return ctx.Err() },
	}
	start := time.Now()
	ok := shutdownAll(context.Background(), 0, slog.New(slog.DiscardHandler), act)
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Errorf("zero-grace shutdown took %s, want immediate", elapsed)
	}
	if !ok {
		t.Fatal("shutdownAll reported ok=false for zero-grace intentional stop")
	}
}

func TestStartupShutdownContextFreshAndBounded(t *testing.T) {
	// Even if some caller context is already cancelled, startup cleanup uses
	// a fresh bounded context (grace <= 0 falls back to the default).
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	_ = cancelled
	ctx, ctxCancel := startupShutdownContext(0)
	defer ctxCancel()
	if ctx.Err() != nil {
		t.Fatalf("fresh startup ctx already done: %v", ctx.Err())
	}
	dl, ok := ctx.Deadline()
	if !ok {
		t.Fatal("startup ctx has no deadline")
	}
	if rem := time.Until(dl); rem < time.Second || rem > 60*time.Second {
		t.Errorf("default startup grace deadline remaining = %s, want component default", rem)
	}

	short, shortCancel := startupShutdownContext(60 * time.Millisecond)
	defer shortCancel()
	dl2, ok := short.Deadline()
	if !ok {
		t.Fatal("short startup ctx has no deadline")
	}
	if rem := time.Until(dl2); rem > 200*time.Millisecond {
		t.Errorf("short startup deadline remaining = %s, want ~60ms", rem)
	}
	// Nil supervisor helpers are no-ops (error before construction).
	cleanupSupervisorBounded(60*time.Millisecond, nil, slog.New(slog.DiscardHandler))
	shutdownSupervisor(context.Background(), nil, slog.New(slog.DiscardHandler))
}
