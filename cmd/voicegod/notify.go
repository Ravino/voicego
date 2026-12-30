package main

import (
	"context"
	"log/slog"
	"time"

	"voicego/internal/safego"
	"voicego/internal/sdnotify"
)

// notifier abstracts sd_notify sends so tests can capture READY/STOPPING/
// WATCHDOG without a real systemd socket.
type notifier interface {
	Notify(state string) (sent bool, err error)
}

type systemdNotifier struct{}

func (systemdNotifier) Notify(state string) (bool, error) { return sdnotify.Notify(state) }

// notifyController owns READY/STOPPING/WATCHDOG lifecycle notifications for
// one daemon run.
type notifyController struct {
	n       notifier
	logger  *slog.Logger
	healthy func() bool

	watchdogInterval time.Duration
	watchdogEnabled  bool
	cancelWatchdog   context.CancelFunc
	watchdogDone     chan struct{}
	stopped          bool
	readySent        bool
}

func newNotifyController(n notifier, logger *slog.Logger, healthy func() bool, interval time.Duration, enabled bool) *notifyController {
	if n == nil {
		n = systemdNotifier{}
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &notifyController{
		n:                n,
		logger:           logger,
		healthy:          healthy,
		watchdogInterval: interval,
		watchdogEnabled:  enabled,
	}
}

func (c *notifyController) send(state string) {
	if c == nil {
		return
	}
	sent, err := c.n.Notify(state)
	if err != nil {
		c.logger.Debug("sd_notify send failed", "state", state, "err", err)
		return
	}
	if !sent {
		c.logger.Debug("sd_notify not sent (no notify socket)", "state", state)
	}
}

// Ready sends READY=1 (after accept loops are launched) and starts the
// watchdog pinger when the environment requested one.
func (c *notifyController) Ready(ctx context.Context) {
	if c == nil || c.stopped || c.readySent {
		return
	}
	c.readySent = true
	c.send("READY=1")
	if c.watchdogEnabled && c.watchdogInterval > 0 && c.cancelWatchdog == nil {
		if ctx == nil {
			ctx = context.Background()
		}
		wctx, cancel := context.WithCancel(ctx)
		c.cancelWatchdog = cancel
		c.watchdogDone = make(chan struct{})
		done := c.watchdogDone
		interval := c.watchdogInterval
		ticker := time.NewTicker(interval)
		go func() {
			defer close(done)
			defer ticker.Stop()
			defer safego.Recover(c.logger, "voicegod.watchdog", nil)
			c.runWatchdog(wctx, ticker.C)
		}()
	}
}

// Stopping sends STOPPING=1 immediately on shutdown signal observation and
// disarms the watchdog so keepalives stop during drain.
func (c *notifyController) Stopping() {
	if c == nil || c.stopped {
		return
	}
	c.stopped = true
	c.stopWatchdog()
	c.send("STOPPING=1")
}

func (c *notifyController) stopWatchdog() {
	if c.cancelWatchdog != nil {
		c.cancelWatchdog()
		c.cancelWatchdog = nil
	}
	if c.watchdogDone != nil {
		<-c.watchdogDone
		c.watchdogDone = nil
	}
}

// maxWatchdogNotifyAttempts bounds consecutive WATCHDOG=1 send attempts
// (initial + retries) on a real notify error before waiting for the next
// regular interval (ADR-0022 §2.4).
const maxWatchdogNotifyAttempts = 3

// watchdogRetryDelay returns clamp(watchdogInterval/4, 1ms, 1s).
func watchdogRetryDelay(interval time.Duration) time.Duration {
	d := interval / 4
	if d < time.Millisecond {
		d = time.Millisecond
	}
	if d > time.Second {
		d = time.Second
	}
	return d
}

// runWatchdog sends WATCHDOG=1 on every tick only while healthy() is true.
// A failed predicate logs a rate-limited WARN (at most once per tick) and
// withholds the keepalive; the process is never terminated by us. On a real
// Notify error (err != nil) it retries after watchdogRetryDelay, up to
// maxWatchdogNotifyAttempts total attempts before the next regular interval;
// sent=false with nil error (no notify socket) does not retry (ADR-0022 §2.4).
func (c *notifyController) runWatchdog(ctx context.Context, ticks <-chan time.Time) {
	retryDelay := watchdogRetryDelay(c.watchdogInterval)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			if c.healthy != nil && !c.healthy() {
				c.logger.Warn("watchdog: health predicate failed; withholding keepalive")
				continue
			}
			for attempt := 0; attempt < maxWatchdogNotifyAttempts; attempt++ {
				sent, err := c.n.Notify("WATCHDOG=1")
				if err == nil {
					if !sent {
						c.logger.Debug("watchdog notify not sent (no notify socket)")
					}
					break
				}
				c.logger.Debug("watchdog notify failed", "err", err, "attempt", attempt+1)
				if attempt == maxWatchdogNotifyAttempts-1 {
					break
				}
				timer := time.NewTimer(retryDelay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}
		}
	}
}

// daemonHealthy is the watchdog health predicate: the server accept loops are
// alive and the supervisor has not begun shutdown. Engine state (including
// terminal DEAD/EXCLUDED) never withholds WATCHDOG=1; systemd supervises
// daemon/accept-loop liveness while engine faults stay in-process and visible
// via state/metrics/503 (ADR-0022 §2.4, amending ADR-0014 §1.5 and ADR-0004
// §2.2).
func daemonHealthy(srv healthyServer, sup aliveSupervisor) func() bool {
	return func() bool {
		if srv == nil || !srv.Healthy() {
			return false
		}
		if sup == nil || !sup.Alive() {
			return false
		}
		return true
	}
}

type healthyServer interface{ Healthy() bool }
type aliveSupervisor interface{ Alive() bool }
