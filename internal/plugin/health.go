package enginehost

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"time"

	plugin "github.com/hashicorp/go-plugin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"voicego/internal/safego"
)

// healthClass is the classification of one health probe result (ADR-0022
// §2.1).
type healthClass int

const (
	healthOK       healthClass = iota // Check returned SERVING
	healthHard                        // process/transport/non-SERVING/other RPC error
	healthDeadline                    // deadline/timeout-class (soft)
	healthStopped                     // our stop/ping cancellation; no signal
	healthExit                        // plugin process exited (hard, reason exit)
)

const healthStatusServing = int32(grpc_health_v1.HealthCheckResponse_SERVING)

// healthProbeResult is the pure input to classifyHealth and the hysteresis
// tracker. elapsed is the probe duration; schedDelay is the watcher's timer
// lateness; overshoot is how far elapsed exceeded HealthPingTimeout.
type healthProbeResult struct {
	status     int32
	err        error
	exited     bool
	stopped    bool
	elapsed    time.Duration
	schedDelay time.Duration
	overshoot  time.Duration
}

// isSoftHealthTimeout matches the deadline-class errors of ADR-0022 §2.1:
// context/OS deadline exceeded, gRPC DeadlineExceeded/ResourceExhausted, gRPC
// Canceled not caused by our own stop, net.Error timeouts, and already-wrapped
// timeout causes. Unavailable/EOF and non-SERVING stay hard.
func isSoftHealthTimeout(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errHealthNotServing) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	if errors.Is(err, context.Canceled) {
		return true
	}
	if errors.Is(err, errTimeoutCause) {
		return true
	}
	if st, ok := status.FromError(err); ok {
		switch st.Code() {
		case codes.DeadlineExceeded, codes.ResourceExhausted, codes.Canceled:
			return true
		}
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	return false
}

// classifyHealth implements the ADR-0022 §2.1 classification matrix.
// stopClosed/pingCanceled report whether the watcher's own stop/ping context
// was canceled; a probe error in that case is our cancellation, not a crash.
func classifyHealth(res healthProbeResult, stopClosed, pingCanceled bool) healthClass {
	if res.stopped || stopClosed || pingCanceled {
		return healthStopped
	}
	if res.exited {
		return healthExit
	}
	if res.err == nil {
		if res.status == healthStatusServing {
			return healthOK
		}
		return healthHard
	}
	if errors.Is(res.err, errHealthNotServing) {
		return healthHard
	}
	if isSoftHealthTimeout(res.err) {
		return healthDeadline
	}
	// Unavailable, io.EOF, transport-closed, Internal and any other RPC error
	// are hard failures (ADR-0022 §2.1).
	return healthHard
}

// healthStarved reports whether a health timeout is attributed to host
// scheduling starvation: timer lateness or probe deadline overshoot strictly
// above threshold (ADR-0022 §2.2).
func healthStarved(schedDelay, overshoot, threshold time.Duration) bool {
	if threshold <= 0 {
		threshold = defaultHealthStarvationThreshold
	}
	return schedDelay > threshold || overshoot > threshold
}

// healthOutcome is the tracker's decision for one probe.
type healthOutcome struct {
	signal           bool // emit the timeout-class health signal
	starved          bool // this deadline failure was load-attributed
	firstStarved     bool // first starved probe of the episode (INFO vs DEBUG)
	recovered        bool // a success ended an episode with starved/soft failures
	starvedProbes    int  // episode counts snapshot on recovery
	deadlineFailures int
}

// healthTracker is the watcher-local hysteresis state machine (ADR-0022
// §2.2). It is not safe for concurrent use; the health watcher is its only
// owner. Methods take now so tests can drive it with a fake clock.
type healthTracker struct {
	streak           int
	firstFailure     time.Time
	starvedProbes    int
	deadlineFailures int
}

// observe processes one classified probe result. Threshold and grace are both
// required for a non-starved deadline signal; starved deadline failures neither
// advance nor reset the soft-failure streak; a success resets everything.
func (t *healthTracker) observe(class healthClass, starved bool, now time.Time, failureThreshold int, grace time.Duration) healthOutcome {
	switch class {
	case healthOK:
		out := healthOutcome{}
		if t.streak > 0 || t.starvedProbes > 0 {
			out.recovered = true
			out.starvedProbes = t.starvedProbes
			out.deadlineFailures = t.deadlineFailures
		}
		t.reset()
		return out
	case healthDeadline:
		if starved {
			out := healthOutcome{starved: true, firstStarved: t.starvedProbes == 0}
			t.starvedProbes++
			return out
		}
		if t.streak == 0 {
			t.firstFailure = now
		}
		t.streak++
		t.deadlineFailures++
		if failureThreshold <= 0 {
			failureThreshold = defaultHealthFailureThreshold
		}
		if grace <= 0 {
			grace = defaultHealthUnresponsiveGrace
		}
		signal := t.streak >= failureThreshold && now.Sub(t.firstFailure) >= grace
		return healthOutcome{signal: signal, deadlineFailures: t.deadlineFailures}
	default:
		// Hard/exit/stopped outcomes are handled immediately by the watcher;
		// they carry no tracker state. A hard failure ends the episode when the
		// watcher exits its generation.
		return healthOutcome{}
	}
}

func (t *healthTracker) reset() {
	t.streak = 0
	t.firstFailure = time.Time{}
	t.starvedProbes = 0
	t.deadlineFailures = 0
}

// jitterDelay returns a uniform duration in [0, max) using math/rand/v2
// (safe for concurrent use). max <= 0 yields 0.
func jitterDelay(max time.Duration) time.Duration {
	if max <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(int64(max)))
}

// defaultHealthTimerWait waits for a jittered probe deadline while remaining
// responsive to stop/ping cancellation, and returns the timer lateness
// (scheduling delay observed by the daemon).
func defaultHealthTimerWait(deadline time.Time, wait time.Duration, stop <-chan struct{}, pingDone <-chan struct{}) (bool, time.Duration) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-stop:
		return false, 0
	case <-pingDone:
		return false, 0
	case <-timer.C:
		lateness := time.Since(deadline)
		if lateness < 0 {
			lateness = 0
		}
		return true, lateness
	}
}

// liveHealthProbe runs the real go-plugin health check bounded by timeout and
// classifies process exit with the bounded 100 ms exit grace (preserving the
// v2.3 behavior that a real exit is reported as reason=exit even under load).
func liveHealthProbe(stop <-chan struct{}, pingCtx context.Context, gpClient *plugin.Client, timeout time.Duration) healthProbeResult {
	if gpClient == nil {
		// Unit-test plugins without a live child keep probing as healthy, as
		// the pre-ADR-0022 watcher did (nil gpClient skipped the ping).
		return healthProbeResult{status: healthStatusServing}
	}
	if gpClient.Exited() {
		return healthProbeResult{exited: true}
	}
	started := time.Now()
	ctx, cancel := context.WithTimeout(pingCtx, timeout)
	err := pingPlugin(ctx, gpClient)
	cancel()
	if err != nil {
		// Bounded grace for go-plugin's Wait observer to publish Exited after
		// the process died; generous enough that a real exit is classified as
		// reason=exit even under load.
		exitWait := time.Now().Add(100 * time.Millisecond)
		for !gpClient.Exited() && time.Now().Before(exitWait) {
			select {
			case <-stop:
				return healthProbeResult{stopped: true, elapsed: time.Since(started)}
			case <-pingCtx.Done():
				return healthProbeResult{stopped: true, elapsed: time.Since(started)}
			case <-time.After(2 * time.Millisecond):
			}
		}
		if gpClient.Exited() {
			return healthProbeResult{exited: true, elapsed: time.Since(started)}
		}
	}
	res := healthProbeResult{err: err, elapsed: time.Since(started)}
	if err == nil {
		res.status = healthStatusServing
	} else if stopClosed(stop) || pingCtx.Err() != nil {
		res.stopped = true
	}
	return res
}

func stopClosed(stop <-chan struct{}) bool {
	select {
	case <-stop:
		return true
	default:
		return false
	}
}

// runHealthWatcher is goroutine #2 (ADR-0022 §2.2/§2.3). It replaces the
// former ticker with a timer loop: the first wait is U[0, interval) so engines
// started together are staggered; subsequent waits are interval + U[0,
// interval). Each deadline failure is classified; load-starved deadlines only
// count metrics/logs and never alter the soft-failure streak, while non-starved
// deadline failures need both HealthFailureThreshold and
// HealthUnresponsiveGrace before emitting one timeout-class health signal.
// Hard failures and process exits still signal immediately. One signal per
// generation maximum; replacing crashCh on each start fences old generations.
func (p *enginePlugin) runHealthWatcher(stop <-chan struct{}, done chan struct{}, pingCtx context.Context, pingCancel context.CancelFunc, gpClient *plugin.Client, crashSend chan error) {
	defer close(done)
	defer pingCancel()
	defer safego.Recover(p.log, "plugin.health_watcher", func(v any) {
		select {
		case crashSend <- fmt.Errorf("%w: health watcher panic: %v", errCrashHealth, v):
		case <-stop:
		}
	})

	interval := p.cfg.HealthInterval
	if interval <= 0 {
		interval = 1 * time.Second
	}
	pingTimeout := p.cfg.healthPingTimeout()
	threshold := p.cfg.healthStarvationThreshold()
	failureThreshold := p.cfg.healthFailureThreshold()
	grace := p.cfg.healthUnresponsiveGrace()
	log := p.log
	metrics := p.cfg.Metrics
	name := p.disc.Name

	tracker := healthTracker{}
	firstWait := true
	pingDone := pingCtx.Done()

	for {
		var wait time.Duration
		if firstWait {
			firstWait = false
			wait = jitterDelay(interval)
			if p.healthJitterHook != nil {
				wait = p.healthJitterHook(interval)
			}
			if wait < 0 {
				wait = 0
			}
		} else {
			j := jitterDelay(interval)
			if p.healthJitterHook != nil {
				j = p.healthJitterHook(interval)
			}
			if j < 0 {
				j = 0
			}
			wait = interval + j
		}

		deadline := time.Now().Add(wait)
		var fired bool
		var lateness time.Duration
		if p.healthTimerHook != nil {
			fired, lateness = p.healthTimerHook(wait, stop, pingDone)
		} else {
			fired, lateness = defaultHealthTimerWait(deadline, wait, stop, pingDone)
		}
		if !fired {
			return
		}
		select {
		case <-stop:
			return
		case <-pingDone:
			return
		default:
		}
		if lateness < 0 {
			lateness = 0
		}

		var res healthProbeResult
		if p.healthProbeHook != nil {
			res = p.healthProbeHook(pingCtx, pingTimeout)
		} else {
			res = liveHealthProbe(stop, pingCtx, gpClient, pingTimeout)
		}
		res.schedDelay = lateness
		overshoot := res.overshoot
		if res.elapsed > pingTimeout {
			if o := res.elapsed - pingTimeout; o > overshoot {
				overshoot = o
			}
		}
		if overshoot < 0 {
			overshoot = 0
		}
		res.overshoot = overshoot

		class := classifyHealth(res, stopClosed(stop), pingCtx.Err() != nil)
		switch class {
		case healthStopped:
			return
		case healthOK:
			now := time.Now()
			out := tracker.observe(class, false, now, failureThreshold, grace)
			if out.recovered {
				log.Info("engine health recovered",
					"starved_probes", out.starvedProbes,
					"deadline_failures", out.deadlineFailures)
			}
		case healthExit:
			select {
			case crashSend <- fmt.Errorf("%w: plugin process exited", errCrashExit):
			case <-stop:
			}
			return
		case healthHard:
			cause := fmt.Errorf("%w: health status %d (not serving)", errCrashHealth, res.status)
			if res.err != nil {
				cause = fmt.Errorf("%w: health ping failed: %v", errCrashHealth, res.err)
			}
			select {
			case crashSend <- cause:
			case <-stop:
			}
			return
		case healthDeadline:
			now := time.Now()
			starved := healthStarved(lateness, overshoot, threshold)
			out := tracker.observe(class, starved, now, failureThreshold, grace)
			if starved {
				metrics.EngineHealthStarved(name)
				attrs := []any{
					"sched_delay_ms", lateness.Milliseconds(),
					"overshoot_ms", overshoot.Milliseconds(),
					"timeout_ms", pingTimeout.Milliseconds(),
					"class", "timeout",
				}
				if out.firstStarved {
					log.Info("engine health starved", attrs...)
				} else {
					log.Debug("engine health starved", attrs...)
				}
				continue
			}
			if out.signal {
				metrics.EngineHealthUnresponsive(name)
				since := time.Duration(0)
				if !tracker.firstFailure.IsZero() {
					since = now.Sub(tracker.firstFailure)
				}
				log.Warn("engine unresponsive",
					"consecutive_failures", tracker.streak,
					"since_first_ms", since.Milliseconds(),
					"ping_timeout_ms", pingTimeout.Milliseconds(),
					"class", "timeout")
				errDetail := errors.New("no response")
				if res.err != nil {
					errDetail = res.err
				}
				select {
				case crashSend <- timeoutCause(fmt.Errorf("unresponsive: %v", errDetail)):
				case <-stop:
				}
				return
			}
		}
	}
}
