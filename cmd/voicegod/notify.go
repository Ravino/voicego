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

// runWatchdog sends WATCHDOG=1 on every tick only while healthy() is true.
// A failed predicate logs a rate-limited WARN (at most once per tick) and
// withholds the keepalive; the process is never terminated by us.
func (c *notifyController) runWatchdog(ctx context.Context, ticks <-chan time.Time) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			if c.healthy != nil && !c.healthy() {
				c.logger.Warn("watchdog: health predicate failed; withholding keepalive")
				continue
			}
			if sent, err := c.n.Notify("WATCHDOG=1"); err != nil {
				c.logger.Debug("watchdog notify failed", "err", err)
			} else if !sent {
				c.logger.Debug("watchdog notify not sent (no notify socket)")
			}
		}
	}
}

// daemonHealthy is the watchdog health predicate: the server accept loops are
// alive and at least one engine is healthy. Supervisor.Healthy() treats
// recoverable DEAD (quarantine/probing pending) as healthy and terminal
// DEAD/EXCLUDED as unhealthy (ADR-0014 §1.5); the predicate itself is
// unchanged.
func daemonHealthy(srv healthyServer, sup healthySupervisor) func() bool {
	return func() bool {
		if srv == nil || !srv.Healthy() {
			return false
		}
		if sup == nil || !sup.Healthy() {
			return false
		}
		return true
	}
}

type healthyServer interface{ Healthy() bool }
type healthySupervisor interface{ Healthy() bool }
