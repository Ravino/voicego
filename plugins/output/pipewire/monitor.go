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

	lostEmitted := false
	resetEmitted := false

	checkHealth := func() {
		lost, resync, status := m.handle.deviceStatus()
		if !lost && m.stalled != nil && m.stalled() {
			lost = true
			status = 0
		}
		if lost && !lostEmitted {
			lostEmitted = true
			reason := "pipewire device lost"
			if status != 0 {
				reason = fmt.Sprintf("pipewire status 0x%x", status)
			}
			m.emit(Event{Kind: EventDeviceLost, Reason: reason})
		}
		if resync && !resetEmitted {
			resetEmitted = true
			rate := m.handle.resetSampleRate()
			reason := "pipewire sample rate changed"
			if rate > 0 {
				reason = fmt.Sprintf("pipewire sample rate changed to %d", rate)
			}
			m.emit(Event{Kind: EventDeviceReset, Reason: reason, SampleRate: rate})
		}
	}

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
			checkHealth()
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

func (m *monitor) Done() <-chan struct{} { return m.done }

func (m *monitor) Underruns() uint64 {
	if m == nil {
		return 0
	}
	return m.total.Load()
}
