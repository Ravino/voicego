package main

import (
	"context"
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

func TestDaemonHealthyPredicate(t *testing.T) {
	srv := &fakeHealthy{}
	sup := &fakeHealthy{}
	pred := daemonHealthy(srv, sup)
	cases := []struct {
		name     string
		srv, sup bool
		want     bool
	}{
		{"both healthy", true, true, true},
		{"server loop dead", false, true, false},
		{"engines all dead", true, false, false},
		{"both unhealthy", false, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv.ok.Store(tc.srv)
			sup.ok.Store(tc.sup)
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
