package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeNotifier struct {
	mu     sync.Mutex
	states []string
}

func (f *fakeNotifier) Notify(state string) (bool, error) {
	f.mu.Lock()
	f.states = append(f.states, state)
	f.mu.Unlock()
	return true, nil
}

func (f *fakeNotifier) snapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.states...)
}

func (f *fakeNotifier) count(state string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, s := range f.states {
		if s == state {
			n++
		}
	}
	return n
}

func waitNotifyCount(t *testing.T, n *fakeNotifier, state string, want int, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if n.count(state) >= want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("notifier never reached %d x %q within %s (states=%v)", want, state, within, n.snapshot())
}

func TestNotifyControllerLifecycle(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var healthy atomic.Bool
	healthy.Store(true)
	n := &fakeNotifier{}
	c := newNotifyController(n, slog.New(slog.DiscardHandler), func() bool { return healthy.Load() }, 10*time.Millisecond, true)

	c.Ready(ctx)
	c.Ready(ctx) // idempotent: only one READY=1
	waitNotifyCount(t, n, "READY=1", 1, time.Second)
	waitNotifyCount(t, n, "WATCHDOG=1", 2, time.Second)
	if got := n.count("READY=1"); got != 1 {
		t.Fatalf("READY=1 count = %d, want 1", got)
	}

	// Unhealthy predicate withholds keepalives.
	healthy.Store(false)
	time.Sleep(15 * time.Millisecond) // let any in-flight tick settle
	before := n.count("WATCHDOG=1")
	time.Sleep(45 * time.Millisecond)
	if after := n.count("WATCHDOG=1"); after != before {
		t.Errorf("watchdog sent %d keepalives while unhealthy, want 0", after-before)
	}

	// Recovery resumes keepalives.
	healthy.Store(true)
	waitNotifyCount(t, n, "WATCHDOG=1", before+1, time.Second)

	// STOPPING=1 is sent once and stops the watchdog.
	c.Stopping()
	states := n.snapshot()
	if got := n.count("STOPPING=1"); got != 1 {
		t.Fatalf("STOPPING=1 count = %d, want 1; states=%v", got, states)
	}
	if got := n.count("READY=1"); got != 1 {
		t.Fatalf("READY=1 count after STOPPING = %d, want 1", got)
	}
	if states[len(states)-1] != "STOPPING=1" {
		t.Fatalf("last notify = %q, want STOPPING=1; states=%v", states[len(states)-1], states)
	}
	watchdogsAfterStopping := n.count("WATCHDOG=1")
	c.Stopping() // idempotent
	c.Ready(ctx) // ignored after STOPPING
	time.Sleep(40 * time.Millisecond)
	states = n.snapshot()
	if got := n.count("WATCHDOG=1"); got != watchdogsAfterStopping {
		t.Errorf("watchdog kept firing after STOPPING: %d -> %d", watchdogsAfterStopping, got)
	}
	if got := n.count("STOPPING=1"); got != 1 {
		t.Errorf("second Stopping sent extra STOPPING: %d", got)
	}
	if got := n.count("READY=1"); got != 1 {
		t.Errorf("Ready after Stopping sent extra READY: %d", got)
	}
	// STOPPING must precede any later states (there should be none).
	for i, s := range states {
		if s == "STOPPING=1" {
			for j := i + 1; j < len(states); j++ {
				if states[j] != "" {
					t.Errorf("state %q sent after STOPPING", states[j])
				}
			}
		}
	}
}

func TestNotifyControllerWatchdogDisabled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := &fakeNotifier{}
	c := newNotifyController(n, nil, func() bool { return true }, 10*time.Millisecond, false)
	c.Ready(ctx)
	time.Sleep(40 * time.Millisecond)
	if got := n.count("READY=1"); got != 1 {
		t.Fatalf("READY=1 count = %d, want 1", got)
	}
	if got := n.count("WATCHDOG=1"); got != 0 {
		t.Fatalf("WATCHDOG=1 count = %d, want 0 when disabled", got)
	}
	c.Stopping()
	if got := n.count("STOPPING=1"); got != 1 {
		t.Fatalf("STOPPING=1 count = %d, want 1", got)
	}
}

type fakeHealthy struct{ ok atomic.Bool }

func (f *fakeHealthy) Healthy() bool { return f.ok.Load() }

type fakeAlive struct {
	alive   atomic.Bool
	healthy atomic.Bool
}

func (f *fakeAlive) Alive() bool   { return f.alive.Load() }
func (f *fakeAlive) Healthy() bool { return f.healthy.Load() }

func TestDaemonHealthyPredicate(t *testing.T) {
	srv := &fakeHealthy{}
	sup := &fakeAlive{}
	pred := daemonHealthy(srv, sup)
	cases := []struct {
		name       string
		srv, alive bool
		supHealthy bool
		want       bool
	}{
		{"server alive + supervisor alive", true, true, true, true},
		{"server accept loop dead", false, true, true, false},
		{"supervisor closed", true, false, true, false},
		{"all engines terminal dead (Healthy false, Alive true)", true, true, false, true},
		{"both down", false, false, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv.ok.Store(tc.srv)
			sup.alive.Store(tc.alive)
			sup.healthy.Store(tc.supHealthy)
			if got := pred(); got != tc.want {
				t.Errorf("daemonHealthy = %v, want %v", got, tc.want)
			}
		})
	}
	if daemonHealthy(nil, sup)() {
		t.Error("nil server reported healthy")
	}
	if daemonHealthy(srv, nil)() {
		t.Error("nil supervisor reported healthy")
	}
}

// scriptedNotifier records WATCHDOG attempts and can fail the first N calls.
type scriptedNotifier struct {
	mu           sync.Mutex
	attempts     int
	sentCount    int
	failRemain   int
	noSocket     bool
	attemptTimes []time.Time
}

func (s *scriptedNotifier) Notify(state string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if state == "WATCHDOG=1" {
		s.attempts++
		s.attemptTimes = append(s.attemptTimes, time.Now())
		if s.failRemain > 0 {
			s.failRemain--
			return false, errors.New("notify failed")
		}
		if s.noSocket {
			return false, nil
		}
		s.sentCount++
	}
	return true, nil
}

func (s *scriptedNotifier) stats() (attempts, sent int, times []time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.attempts, s.sentCount, append([]time.Time(nil), s.attemptTimes...)
}

func TestWatchdogNotifyRetrySucceedsBeforeNextInterval(t *testing.T) {
	n := &scriptedNotifier{failRemain: 1}
	c := newNotifyController(n, slog.New(slog.DiscardHandler), func() bool { return true }, 40*time.Millisecond, true)
	c.watchdogInterval = 40 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ticks := make(chan time.Time, 1)
	done := make(chan struct{})
	go func() { defer close(done); c.runWatchdog(ctx, ticks) }()
	ticks <- time.Now()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		a, sent, _ := n.stats()
		if sent == 1 && a == 2 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	attempts, sent, times := n.stats()
	if attempts != 2 || sent != 1 {
		t.Fatalf("retry result attempts=%d sent=%d, want 2/1", attempts, sent)
	}
	if gap := times[1].Sub(times[0]); gap >= 40*time.Millisecond {
		t.Errorf("retry gap = %s, want < interval 40ms", gap)
	}
	// One manual tick only: no further attempts after the retry succeeds.
	time.Sleep(30 * time.Millisecond)
	if attempts2, _, _ := n.stats(); attempts2 != 2 {
		t.Errorf("attempts after success = %d, want 2", attempts2)
	}
	cancel()
	<-done
}

func TestWatchdogNotifyRetryBounded(t *testing.T) {
	n := &scriptedNotifier{failRemain: 100}
	c := newNotifyController(n, slog.New(slog.DiscardHandler), func() bool { return true }, 40*time.Millisecond, true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ticks := make(chan time.Time, 1)
	done := make(chan struct{})
	go func() { defer close(done); c.runWatchdog(ctx, ticks) }()
	ticks <- time.Now()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if a, _, _ := n.stats(); a >= maxWatchdogNotifyAttempts {
			break
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(30 * time.Millisecond)
	attempts, sent, _ := n.stats()
	if attempts != maxWatchdogNotifyAttempts || sent != 0 {
		t.Fatalf("bounded retry attempts=%d sent=%d, want %d/0", attempts, sent, maxWatchdogNotifyAttempts)
	}
	cancel()
	<-done
}

func TestWatchdogNotifyNoSocketDoesNotRetry(t *testing.T) {
	n := &scriptedNotifier{noSocket: true}
	c := newNotifyController(n, slog.New(slog.DiscardHandler), func() bool { return true }, 40*time.Millisecond, true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ticks := make(chan time.Time, 1)
	done := make(chan struct{})
	go func() { defer close(done); c.runWatchdog(ctx, ticks) }()
	ticks <- time.Now()
	time.Sleep(30 * time.Millisecond)
	if attempts, _, _ := n.stats(); attempts != 1 {
		t.Fatalf("sent=false attempts=%d, want 1 (no retry)", attempts)
	}
	cancel()
	<-done
}

func TestWatchdogRetryCancelsPromptly(t *testing.T) {
	n := &scriptedNotifier{failRemain: 100}
	// interval/4 clamps to 1s; cancel while sleeping between retry attempts.
	c := newNotifyController(n, slog.New(slog.DiscardHandler), func() bool { return true }, 4*time.Second, true)
	ctx, cancel := context.WithCancel(context.Background())
	ticks := make(chan time.Time, 1)
	done := make(chan struct{})
	go func() { defer close(done); c.runWatchdog(ctx, ticks) }()
	ticks <- time.Now()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if a, _, _ := n.stats(); a >= 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	start := time.Now()
	cancel()
	select {
	case <-done:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("runWatchdog did not cancel promptly during retry backoff")
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Errorf("cancel latency = %s, want <100ms", elapsed)
	}
}

// TestLintSendsNoReady: -lint never sends READY=1 even when NOTIFY_SOCKET is
// configured.
func TestLintSendsNoReady(t *testing.T) {
	dir, err := os.MkdirTemp("", "vg-n-")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockPath := filepath.Join(dir, "notify.sock")
	pc, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: sockPath, Net: "unixgram"})
	if err != nil {
		t.Fatalf("ListenUnixgram: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	t.Setenv("NOTIFY_SOCKET", sockPath)

	f := setupLintFixture(t, lintFixtureOpts{
		engineName:      "stubeng",
		defEngine:       "stubeng",
		defOutputModule: "null",
	})
	if err := lintConfig(f.rootPath); err != nil {
		t.Fatalf("lintConfig: %v", err)
	}
	_ = pc.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	buf := make([]byte, 64)
	n, err := pc.Read(buf)
	if err == nil {
		t.Fatalf("lint sent a notify payload %q, want none", string(buf[:n]))
	}
	if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
		t.Fatalf("notify read error = %v, want read timeout (no payload)", err)
	}
}
