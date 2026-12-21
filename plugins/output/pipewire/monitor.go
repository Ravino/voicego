package pipewire

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"
)

const (
	monitorInterval    = 250 * time.Millisecond
	devicePollInterval = 100 * time.Millisecond
)

// monitor drains the RT underrun counter and polls asynchronous device health.
// It is the only sender on the events channel (cap 1, non-blocking/coalescing
// sends) and exits before Close closes the channel.
type monitor struct {
	handle pipewireHandle
	logger *slog.Logger
	name   string

	events  chan<- Event
	stalled func() bool

	// Stall-fallback confirmation state (monitor goroutine only). The writer's
	// rtStalled latch is advisory: a poll only arms a candidate, and emitting
	// requires a second consecutive health poll with the same RT progress and
	// queued ring bytes, then a final re-check right before emitting. This
	// prevents a stale latch or a clearRTStalled racing the poll from producing
	// a false device-lost event, while a genuinely wedged RT consumer still
	// emits within two polls (~200 ms) after the writer's grace window.
	stallCandidate bool
	stallProgress  uint64
	stallReadSpace int

	lostEmitted  bool
	resetEmitted bool

	total atomic.Uint64
	done  chan struct{}
}

func newMonitor(handle pipewireHandle, logger *slog.Logger, clientName string, events chan<- Event, stalled func() bool) *monitor {
	return &monitor{
		handle:  handle,
		logger:  logger,
		name:    clientName,
		events:  events,
		stalled: stalled,
		done:    make(chan struct{}),
	}
}

func (m *monitor) start(ctx context.Context) {
	go m.run(ctx)
}

func (m *monitor) emit(ev Event) {
	if m.events == nil {
		return
	}
	select {
	case m.events <- ev:
	default:
	}
}

func (m *monitor) run(ctx context.Context) {
	defer close(m.done)
	underrunTick := time.NewTicker(monitorInterval)
	defer underrunTick.Stop()
	healthTick := time.NewTicker(devicePollInterval)
	defer healthTick.Stop()

	for {
		select {
		case <-ctx.Done():
			if n := m.handle.readUnderruns(); n > 0 {
				m.total.Add(n)
				if m.logger != nil {
					m.logger.Warn("pipewire underrun",
						"module", m.name, "count", n, "phase", "shutdown")
				}
			}
			return
		case <-healthTick.C:
			m.checkHealth()
		case <-underrunTick.C:
			if n := m.handle.readUnderruns(); n > 0 {
				m.total.Add(n)
				if m.logger != nil {
					m.logger.Warn("pipewire underrun",
						"module", m.name, "count", n)
				}
			}
		}
	}
}

// checkHealth runs one device-health poll. It is called only by the monitor
// goroutine in production; tests may call it synchronously to exercise the
// stall-fallback confirmation state machine deterministically.
func (m *monitor) checkHealth() {
	lost, resync, status := m.handle.deviceStatus()
	rtStalled := false
	if !lost && m.stalled != nil && m.stalled() {
		prog := m.handle.rtProgress()
		rs := m.handle.readSpace()
		switch {
		case rs <= 0:
			m.stallCandidate = false
		case m.stallCandidate && prog == m.stallProgress && rs == m.stallReadSpace:
			// Final re-check immediately before classification so a recovery
			// or clearRTStalled racing this poll suppresses the event.
			if m.stalled() && m.handle.rtProgress() == prog && m.handle.readSpace() == rs {
				lost = true
				rtStalled = true
				status = 0
			} else {
				m.stallCandidate = false
			}
		default:
			m.stallCandidate = true
			m.stallProgress = prog
			m.stallReadSpace = rs
		}
	} else {
		m.stallCandidate = false
	}
	if lost && !m.lostEmitted {
		m.lostEmitted = true
		reason := "pipewire device lost"
		if rtStalled {
			reason = "pipewire RT consumer stalled"
		} else if status != 0 {
			reason = fmt.Sprintf("pipewire status 0x%x", status)
		}
		if m.logger != nil {
			m.logger.Debug("pipewire: device event",
				"module", m.name,
				"kind", "lost",
				"reason", reason,
				"status", status,
				"rt_stalled", rtStalled)
		}
		m.emit(Event{Kind: EventDeviceLost, Reason: reason})
	}
	if resync && !m.resetEmitted {
		m.resetEmitted = true
		rate := m.handle.resetSampleRate()
		reason := "pipewire sample rate changed"
		if rate > 0 {
			reason = fmt.Sprintf("pipewire sample rate changed to %d", rate)
		}
		m.emit(Event{Kind: EventDeviceReset, Reason: reason, SampleRate: rate})
	}
}

func (m *monitor) Done() <-chan struct{} { return m.done }

func (m *monitor) Underruns() uint64 {
	if m == nil {
		return 0
	}
	return m.total.Load()
}
