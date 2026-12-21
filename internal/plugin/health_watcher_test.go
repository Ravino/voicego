package enginehost

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"voicego/internal/metrics"
)

// TestAbandonedHealthWatcherCrashIgnoredAfterRespawn is the P2-4 deterministic
// regression: a watcher that was abandoned because it did not stop within the
// bound later delivers its crash report on the previous generation's channel.
// After a respawn installs a new watcher generation, that stale report must
// not reach the manager or transition the healthy engine.
func TestAbandonedHealthWatcherCrashIgnoredAfterRespawn(t *testing.T) {
	reg := metrics.New()
	cfg := Config{
		Logger:            slog.New(slog.DiscardHandler),
		HealthInterval:    time.Hour, // no ticks during the test
		HealthPingTimeout: 10 * time.Millisecond,
		Backoff:           []time.Duration{}, // accepted crash -> immediate DEAD
		DisableRecovery:   true,
		Metrics:           reg,
	}
	var wg sync.WaitGroup
	p := newEnginePlugin(Discovered{Name: "stub"}, LoadEager, "", cfg, &wg)
	ep := p.startEpoch()
	ep.client = &Client{gen: ep.id}
	p.commitReady(ep, &Catalog{}, readySpawn)

	// Generation 1: a watcher stuck past the stop bound (ignores healthStop).
	oldCrash := make(chan error, 1)
	p.healthStop = make(chan struct{})
	p.healthDone = make(chan struct{})
	p.healthCrash = oldCrash
	release := make(chan struct{})
	oldDone := make(chan struct{})
	go func() {
		defer close(oldDone)
		<-release
		oldCrash <- fmt.Errorf("%w: stale crash from abandoned watcher", errCrashHealth)
	}()

	p.stopHealthWatcher() // abandons the stuck watcher after ~2x ping timeout

	// Generation 2 (respawn): a fresh watcher channel replaces the old one.
	p.startHealthWatcher()
	currentCrash := p.healthCrash
	if currentCrash == nil {
		t.Fatal("startHealthWatcher did not publish a crash channel")
	}
	if currentCrash == oldCrash {
		t.Fatal("respawned watcher reused the abandoned generation's crash channel")
	}

	ctx, cancel := context.WithCancel(context.Background())
	wg.Add(1)
	go p.manage(ctx)

	// Let the abandoned watcher deliver its late crash into its detached
	// channel, then deliver a real crash on the current generation.
	close(release)
	select {
	case <-oldDone:
	case <-time.After(time.Second):
		t.Fatal("abandoned watcher did not deliver its late crash")
	}
	// The stale report landed on the detached generation-1 channel; the
	// manager selects only on the generation-2 channel, so state is untouched.
	if st := p.getState(); st != StateReady {
		t.Fatalf("state after stale crash = %s, want READY (stale report must be ignored)", st)
	}

	currentCrash <- fmt.Errorf("%w: current crash", errCrashHealth)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if p.getState() == StateDead {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if st := p.getState(); st != StateDead {
		t.Fatalf("state after current-generation crash = %s, want DEAD", st)
	}
	if err := p.snapErr(); err == nil || !strings.Contains(err.Error(), "current crash") {
		t.Fatalf("lastErr = %v, want the current-generation crash", err)
	}
	cancel()
	wg.Wait()
}
