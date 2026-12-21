package enginehost

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"voicego/internal/metrics"
)

type clientRing struct {
	mu    sync.Mutex
	items []*Client
}

func (r *clientRing) add(c *Client) {
	r.mu.Lock()
	r.items = append(r.items, c)
	if len(r.items) > 16 {
		r.items = r.items[len(r.items)-16:]
	}
	r.mu.Unlock()
}

func (r *clientRing) at(i int) *Client {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.items) == 0 {
		return nil
	}
	return r.items[i%len(r.items)]
}

// M4 §6 test 11: concurrent invariant and race stress. Workers continuously
// EnsureReady, send current-client, stale-client and legacy wedge signals while
// a checker samples the published P1 invariants and the manager observer
// validates manager-loop cleanup invariants. Any violation fails the test.
func TestGenerationInvariantRace(t *testing.T) {
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	reg := metrics.New()
	s := newRecoverySupervisor(t, dir, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Metrics = reg
		c.Backoff = []time.Duration{2 * time.Millisecond, 2 * time.Millisecond}
		c.RecoveryCooldown = 5 * time.Millisecond
		c.RecoveryCooldownMax = 10 * time.Millisecond
		c.RecoveryMaxAttempts = -1 // unlimited: always recoverable
		c.StableResetAfter = 10 * time.Millisecond
	})
	p := s.plugins["stub"]
	obs := installManagerObserver(s, p)
	bootSupervisor(t, s)
	_ = waitReadyClient(t, s, "stub", 5*time.Second)

	stopChecker := make(chan struct{})
	checkerDone := make(chan struct{})
	go func() {
		defer close(checkerDone)
		ticker := time.NewTicker(500 * time.Microsecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopChecker:
				return
			case <-ticker.C:
			}
			pub := snapshotPublished(p)
			for _, v := range publishedP1Violations(pub) {
				obs.addViolation("published: %s", v)
			}
		}
	}()

	workerCtx, cancelWorkers := context.WithCancel(context.Background())
	var ring clientRing
	var counter atomic.Uint64
	var attempts atomic.Uint64
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for workerCtx.Err() == nil {
				cctx, cancel := context.WithTimeout(workerCtx, 2*time.Second)
				client, err := s.EnsureReady(cctx, "stub")
				cancel()
				if err != nil {
					select {
					case <-workerCtx.Done():
						return
					case <-time.After(time.Millisecond):
					}
					continue
				}
				attempts.Add(1)
				ring.add(client)
				n := counter.Add(1) + uint64(id)
				switch n % 8 {
				case 0:
					_ = s.RestartOnWedge("stub") // legacy unbound
				case 1, 2:
					if stale := ring.at(int(n)); stale != nil {
						_ = s.RestartOnWedgeClient("stub", stale)
					}
				default:
					_ = s.RestartOnWedgeClient("stub", client)
				}
				select {
				case <-workerCtx.Done():
					return
				case <-time.After(time.Millisecond):
				}
			}
		}(i)
	}

	time.Sleep(600 * time.Millisecond)
	cancelWorkers()
	wg.Wait()

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutCancel()
	if err := s.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	close(stopChecker)
	<-checkerDone

	if attempts.Load() == 0 {
		t.Fatal("stress workers made no EnsureReady progress")
	}
	if totalCrashCount(reg) == 0 {
		t.Fatal("stress run produced no crashes")
	}
	att, _, _, _, _ := recoveryMetricValues(reg, "stub")
	if att == 0 {
		t.Fatal("stress run produced no recovery attempts")
	}
	requireNoViolations(t, obs)

	// Shutdown must leave a clean terminal published and manager state.
	pub := snapshotPublished(p)
	if pub.state != StateDead || pub.liveEpoch != nil || pub.client != nil || pub.deadRecoverable {
		t.Fatalf("published state after shutdown: state=%s liveEpoch=%p client=%p recoverable=%v",
			pub.state, pub.liveEpoch, pub.client, pub.deadRecoverable)
	}
	if p.epoch != nil || p.stableTimer != nil || p.recoveryTimer != nil ||
		p.healthStop != nil || p.healthDone != nil || p.healthCrash != nil || p.healthGen != 0 ||
		p.recoveryPhase != recoveryTerminal || p.pid.Load() != 0 {
		t.Fatalf("manager state not torn down: epoch=%p stable=%p recovery=%p healthStop=%p healthDone=%p healthCrash=%p healthGen=%d phase=%v pid=%d",
			p.epoch, p.stableTimer, p.recoveryTimer, p.healthStop, p.healthDone, p.healthCrash, p.healthGen, p.recoveryPhase, p.pid.Load())
	}
}
