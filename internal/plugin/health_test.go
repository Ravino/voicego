package enginehost

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"voicego/internal/metrics"
)

type timeoutNetError struct{}

func (timeoutNetError) Error() string   { return "i/o timeout" }
func (timeoutNetError) Timeout() bool   { return true }
func (timeoutNetError) Temporary() bool { return true }

func TestClassifyHealth(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		res          healthProbeResult
		stopClosed   bool
		pingCanceled bool
		want         healthClass
	}{
		{"serving ok", healthProbeResult{status: healthStatusServing}, false, false, healthOK},
		{"context deadline", healthProbeResult{err: context.DeadlineExceeded}, false, false, healthDeadline},
		{"grpc deadline", healthProbeResult{err: status.Error(codes.DeadlineExceeded, "deadline")}, false, false, healthDeadline},
		{"grpc resource exhausted", healthProbeResult{err: status.Error(codes.ResourceExhausted, "busy")}, false, false, healthDeadline},
		{"grpc canceled no stop", healthProbeResult{err: status.Error(codes.Canceled, "canceled")}, false, false, healthDeadline},
		{"context canceled no stop", healthProbeResult{err: context.Canceled}, false, false, healthDeadline},
		{"canceled with stop", healthProbeResult{err: status.Error(codes.Canceled, "canceled")}, true, false, healthStopped},
		{"deadline with ping canceled", healthProbeResult{err: context.DeadlineExceeded}, false, true, healthStopped},
		{"stopped flag", healthProbeResult{err: context.DeadlineExceeded, stopped: true}, false, false, healthStopped},
		{"ok with stop closed", healthProbeResult{status: healthStatusServing}, true, false, healthStopped},
		{"exit with ping canceled", healthProbeResult{exited: true}, false, true, healthStopped},
		{"unavailable hard", healthProbeResult{err: status.Error(codes.Unavailable, "down")}, false, false, healthHard},
		{"eof hard", healthProbeResult{err: io.EOF}, false, false, healthHard},
		{"internal hard", healthProbeResult{err: status.Error(codes.Internal, "boom")}, false, false, healthHard},
		{"not serving response", healthProbeResult{status: int32(grpc_health_v1.HealthCheckResponse_NOT_SERVING)}, false, false, healthHard},
		{"unknown status response", healthProbeResult{status: int32(grpc_health_v1.HealthCheckResponse_UNKNOWN)}, false, false, healthHard},
		{"not serving error", healthProbeResult{err: errHealthNotServing}, false, false, healthHard},
		{"process exited", healthProbeResult{exited: true}, false, false, healthExit},
		{"process exited with ping error", healthProbeResult{exited: true, err: status.Error(codes.Unavailable, "gone")}, false, false, healthExit},
		{"net timeout", healthProbeResult{err: timeoutNetError{}}, false, false, healthDeadline},
		{"load timeout wrapped", healthProbeResult{err: isLoadTimeoutWrap()}, false, false, healthDeadline},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyHealth(tc.res, tc.stopClosed, tc.pingCanceled); got != tc.want {
				t.Errorf("classifyHealth = %v, want %v", got, tc.want)
			}
		})
	}
}

func isLoadTimeoutWrap() error {
	return timeoutCause(context.DeadlineExceeded)
}

func TestHealthStarvationBoundary(t *testing.T) {
	t.Parallel()
	const th = 250 * time.Millisecond
	cases := []struct {
		name             string
		sched, overshoot time.Duration
		want             bool
	}{
		{"below", 249 * time.Millisecond, 0, false},
		{"exact threshold is below (strict >)", th, 0, false},
		{"above", th + time.Nanosecond, 0, true},
		{"overshoot below", 0, 249 * time.Millisecond, false},
		{"overshoot exact", 0, th, false},
		{"overshoot above", 0, th + time.Nanosecond, true},
		{"either triggers", 0, 300 * time.Millisecond, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := healthStarved(tc.sched, tc.overshoot, th); got != tc.want {
				t.Errorf("healthStarved(%v,%v,%v)=%v want %v", tc.sched, tc.overshoot, th, got, tc.want)
			}
		})
	}
}

func TestHealthTrackerHysteresis(t *testing.T) {
	t.Parallel()
	const threshold = 3
	const grace = 8 * time.Second
	base := time.Unix(1700000000, 0)

	t.Run("threshold and grace both required", func(t *testing.T) {
		tr := healthTracker{}
		if out := tr.observe(healthDeadline, false, base, threshold, grace); out.signal {
			t.Fatal("signal after first failure")
		}
		if out := tr.observe(healthDeadline, false, base.Add(time.Second), threshold, grace); out.signal {
			t.Fatal("signal after second failure")
		}
		// Threshold reached, grace not elapsed.
		if out := tr.observe(healthDeadline, false, base.Add(2*time.Second), threshold, grace); out.signal {
			t.Fatal("signal before grace elapsed")
		}
		// Grace met but streak below threshold in a fresh tracker.
		tr2 := healthTracker{}
		tr2.observe(healthDeadline, false, base, threshold, grace)
		if out := tr2.observe(healthDeadline, false, base.Add(9*time.Second), threshold, grace); out.signal {
			t.Fatal("signal with streak 2 < threshold 3")
		}
		// Both met.
		if out := tr.observe(healthDeadline, false, base.Add(9*time.Second), threshold, grace); !out.signal {
			t.Fatal("no signal after threshold+grace")
		}
	})

	t.Run("starved failures neither advance nor reset streak", func(t *testing.T) {
		tr := healthTracker{}
		tr.observe(healthDeadline, false, base, threshold, grace)
		tr.observe(healthDeadline, false, base.Add(time.Second), threshold, grace)
		for i := 0; i < 5; i++ {
			out := tr.observe(healthDeadline, true, base.Add(2*time.Second), threshold, grace)
			if out.signal {
				t.Fatal("starved failure signaled")
			}
			if i == 0 && !out.firstStarved {
				t.Fatal("first starved probe not marked")
			}
			if i > 0 && out.firstStarved {
				t.Fatal("subsequent starved probe marked first")
			}
		}
		if tr.streak != 2 || tr.starvedProbes != 5 {
			t.Fatalf("state streak=%d starved=%d, want 2/5", tr.streak, tr.starvedProbes)
		}
		// One more non-starved failure reaches threshold; grace elapsed since
		// the original firstFailure (starved probe did not reset it).
		if out := tr.observe(healthDeadline, false, base.Add(9*time.Second), threshold, grace); !out.signal {
			t.Fatal("no signal after threshold+grace with starved probes interleaved")
		}
	})

	t.Run("success resets and reports recovery", func(t *testing.T) {
		tr := healthTracker{}
		tr.observe(healthDeadline, false, base, threshold, grace)
		tr.observe(healthDeadline, true, base.Add(time.Second), threshold, grace)
		out := tr.observe(healthOK, false, base.Add(2*time.Second), threshold, grace)
		if !out.recovered || out.starvedProbes != 1 || out.deadlineFailures != 1 {
			t.Fatalf("recovery outcome = %+v, want recovered starved=1 deadline=1", out)
		}
		if tr.streak != 0 || tr.starvedProbes != 0 || tr.deadlineFailures != 0 || !tr.firstFailure.IsZero() {
			t.Fatalf("tracker not reset: %+v", tr)
		}
		// After reset a single failure is streak 1 again.
		out = tr.observe(healthDeadline, false, base.Add(20*time.Second), threshold, grace)
		if out.signal || tr.streak != 1 {
			t.Fatalf("post-reset failure signal=%v streak=%d", out.signal, tr.streak)
		}
	})

	t.Run("clean success does not report recovery", func(t *testing.T) {
		tr := healthTracker{}
		out := tr.observe(healthOK, false, base, threshold, grace)
		if out.recovered {
			t.Fatal("clean success reported recovery")
		}
	})

	t.Run("hard and exit carry no tracker signal", func(t *testing.T) {
		tr := healthTracker{}
		for _, class := range []healthClass{healthHard, healthExit, healthStopped} {
			if out := tr.observe(class, false, base, threshold, grace); out.signal {
				t.Errorf("class %v produced tracker signal", class)
			}
		}
	})
}

func TestHealthWatcherStarvedNoCrash(t *testing.T) {
	reg := metrics.New()
	logBuf := &recLogBuffer{}
	logger := slog.New(slog.NewJSONHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	cfg := Config{
		Logger:                    logger,
		Metrics:                   reg,
		HealthInterval:            5 * time.Millisecond,
		HealthPingTimeout:         10 * time.Millisecond,
		HealthFailureThreshold:    2,
		HealthUnresponsiveGrace:   15 * time.Millisecond,
		HealthStarvationThreshold: 250 * time.Millisecond,
	}
	var wg sync.WaitGroup
	p := newEnginePlugin(Discovered{Name: "stub"}, LoadEager, "", cfg, &wg)
	ep := p.startEpoch()
	ep.client = &Client{gen: ep.id}
	p.commitReady(ep, &Catalog{}, readySpawn)

	var starved atomic.Bool
	starved.Store(true)
	p.healthJitterHook = func(time.Duration) time.Duration { return 0 }
	p.healthTimerHook = func(_ time.Duration, stop, pingDone <-chan struct{}) (bool, time.Duration) {
		select {
		case <-stop:
			return false, 0
		case <-pingDone:
			return false, 0
		case <-time.After(time.Millisecond):
		}
		if starved.Load() {
			return true, 500 * time.Millisecond
		}
		return true, 0
	}
	p.healthProbeHook = func(ctx context.Context, _ time.Duration) healthProbeResult {
		if starved.Load() {
			return healthProbeResult{err: context.DeadlineExceeded}
		}
		return healthProbeResult{status: healthStatusServing}
	}
	p.startHealthWatcher()

	waitForCond(t, "starved probes counted past threshold+grace", 2*time.Second, func() bool {
		snap := reg.Snapshot()
		n, _ := engineCountMetric(snap.EngineHealthStarved, "stub")
		return n >= 5
	})
	// Give it time well past grace; a non-starved tracker would have signaled.
	time.Sleep(40 * time.Millisecond)
	select {
	case err := <-p.healthCrash:
		t.Fatalf("starved probes emitted health crash: %v", err)
	default:
	}
	if st := p.getState(); st != StateReady {
		t.Fatalf("state after starved probes = %s, want READY", st)
	}
	snap := reg.Snapshot()
	if n, _ := engineCountMetric(snap.EngineHealthUnresponsive, "stub"); n != 0 {
		t.Errorf("EngineHealthUnresponsive = %d, want 0", n)
	}
	if len(snap.EngineCrashes) != 0 {
		t.Errorf("engine crashes = %+v, want none", snap.EngineCrashes)
	}
	if len(snap.EngineRestartAttempts) != 0 || snap.EngineRestarts != 0 {
		t.Errorf("restarts recorded under starvation: attempts=%+v ok=%d", snap.EngineRestartAttempts, snap.EngineRestarts)
	}

	// Clearing the starvation lets probes succeed; no recovery/restart is needed.
	starved.Store(false)
	waitForCond(t, "recovered log after starved episode", 2*time.Second, func() bool {
		logs := logBuf.String()
		return strings.Contains(logs, `"msg":"engine health recovered"`) &&
			strings.Contains(logs, `"starved_probes":`)
	})
	if !strings.Contains(logBuf.String(), `"msg":"engine health starved"`) {
		t.Error("missing engine health starved log")
	}
	p.stopHealthWatcher()
	if st := p.getState(); st != StateReady {
		t.Fatalf("state after recovery = %s, want READY", st)
	}
}

func TestHealthConfigDefaults(t *testing.T) {
	t.Parallel()
	cfg := Config{}.withDefaults()
	if cfg.HealthInterval != time.Second || cfg.HealthPingTimeout != 2*time.Second {
		t.Errorf("interval/timeout defaults = %v/%v, want 1s/2s", cfg.HealthInterval, cfg.HealthPingTimeout)
	}
	if cfg.HealthFailureThreshold != 3 || cfg.HealthUnresponsiveGrace != 8*time.Second ||
		cfg.HealthStarvationThreshold != 250*time.Millisecond || cfg.TimeoutBackoffMax != 5*time.Minute {
		t.Errorf("resilience defaults = %d/%v/%v/%v, want 3/8s/250ms/5m",
			cfg.HealthFailureThreshold, cfg.HealthUnresponsiveGrace,
			cfg.HealthStarvationThreshold, cfg.TimeoutBackoffMax)
	}
	// Hand-built Config (no withDefaults) falls back through the helpers.
	bare := Config{}
	if bare.healthPingTimeout() != 2*time.Second ||
		bare.healthFailureThreshold() != 3 ||
		bare.healthUnresponsiveGrace() != 8*time.Second ||
		bare.healthStarvationThreshold() != 250*time.Millisecond ||
		bare.timeoutBackoffMax() != 5*time.Minute {
		t.Errorf("hand-built Config helpers = %v/%d/%v/%v/%v",
			bare.healthPingTimeout(), bare.healthFailureThreshold(),
			bare.healthUnresponsiveGrace(), bare.healthStarvationThreshold(),
			bare.timeoutBackoffMax())
	}
}

func TestIsLoadTimeoutGoPluginStartTimeout(t *testing.T) {
	t.Parallel()
	// go-plugin's StartTimeout wins the race against our HandshakeTimeout
	// context occasionally and returns an untyped error; it must still be
	// classified timeout-class (ADR-0022 §2.1).
	startTimeout := errors.New("timeout while waiting for plugin to start")
	if !isLoadTimeout(startTimeout) {
		t.Error("go-plugin start timeout not classified as load timeout")
	}
	wrapped := &SpawnError{Engine: "fake", Phase: "handshake", Err: startTimeout}
	if !isLoadTimeout(wrapped) {
		t.Error("wrapped go-plugin start timeout not classified as load timeout")
	}
	if isLoadTimeout(errors.New("plugin exited before we could connect")) {
		t.Error("process exit during start must stay hard-class")
	}
	if !isLoadTimeout(timeoutNetError{}) {
		t.Error("net.Error.Timeout() not classified as load timeout")
	}
}
