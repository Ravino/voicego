package jack2

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"
)

// monitorInterval is the cadence at which the monitor goroutine drains
// the C-side underrun counter. 250 ms is the architect §4.7 setting:
// fast enough to surface XRUNs while the operator's diagnosing audio
// hiccups, slow enough to avoid spinning the scheduler.
const monitorInterval = 250 * time.Millisecond

// devicePollInterval is the independent device-health cadence added by the
// supervision contract §3.2: fast enough that a JACK server shutdown is
// reported as EventDeviceLost within ~100 ms, independent of the underrun
// log cadence.
const devicePollInterval = 100 * time.Millisecond

// monitor is the Sink's underrun-counter scraper and device-health poller.
// It reads readUnderruns every monitorInterval (WARN on non-zero) and
// deviceStatus every devicePollInterval (emits at most one EventDeviceLost
// and one EventDeviceReset over the sink's lifetime). One per opened Sink.
//
// Lifecycle (DESIGN_PHASE2.md §6 row 6):
//   - Spawned by Plugin.Open right after the writer.
//   - Owner: the jack2Sink instance returned by Plugin.Open.
//   - Stop: Sink.Close cancels monitorCtx; the goroutine observes
//     ctx.Done in its select and exits. The monitor's done chan is
//     closed; Sink.Close waits on it before returning so we don't
//     leak the goroutine past Close. Closing is also the ordering barrier
//     that guarantees no event send can race the events-channel close.
//   - Observation point: monitor's for-select loop.
type monitor struct {
	handle jackHandle
	logger *slog.Logger
	name   string

	// events is the sink's event channel (cap 1). The monitor is the only
	// sender; it sends non-blocking and coalesces duplicates (contract §3.1).
	events chan<- Event

	// stalled is an optional fallback liveness probe (writer RT-consumption
	// stall detector). Used only when the backend has not itself reported
	// loss; nil disables the fallback.
	stalled func() bool

	// total accumulates every non-zero delta drained from
	// readUnderruns (periodic ticks + final shutdown drain). It is the
	// cumulative count exposed by jack2Sink/APIPlugin Underruns(); read
	// concurrently by the diagnostics poller, so atomic.
	total atomic.Uint64

	done chan struct{}
}

func newMonitor(handle jackHandle, logger *slog.Logger, clientName string, events chan<- Event, stalled func() bool) *monitor {
	return &monitor{
		handle:  handle,
		logger:  logger,
		name:    clientName,
		events:  events,
		stalled: stalled,
		done:    make(chan struct{}),
	}
}

// start spawns the monitor goroutine bound to ctx. Returns immediately;
// callers wait for Done() after cancelling ctx.
func (m *monitor) start(ctx context.Context) {
	// The monitor goroutine. Owner: this monitor (and thus the Sink).
	// Stop: cancel ctx (Sink.Close calls the cancel func it stashed
	// at Open). Observation point: for-select loop body in m.run.
	go m.run(ctx)
}

// emitOnce delivers ev on the events channel without blocking. It is called
// only by the monitor goroutine. The caller tracks per-kind dedupe state, so
// duplicates are coalesced here.
func (m *monitor) emit(ev Event) {
	if m.events == nil {
		return
	}
	select {
	case m.events <- ev:
	default:
		// Buffered channel already holds an unread event; coalesce rather
		// than blocking the monitor (or the sink's Close path).
	}
}

func (m *monitor) run(ctx context.Context) {
	defer close(m.done)
	underrunTick := time.NewTicker(monitorInterval)
	defer underrunTick.Stop()
	healthTick := time.NewTicker(devicePollInterval)
	defer healthTick.Stop()

	// Monitor-goroutine-local dedupe state: sticky backend flags stay set
	// for the handle's lifetime, so emit each lifecycle transition once.
	lostEmitted := false
	resetEmitted := false

	checkHealth := func() {
		lost, resync, status := m.handle.deviceStatus()
		if !lost && m.stalled != nil && m.stalled() {
			// Fallback: the shutdown callback never fired (older libjack) and
			// the RT consumer stopped draining a full ringbuffer. Report the
			// same EventDeviceLost so the arbiter closes and reopens.
			lost = true
			status = 0
		}
		if lost && !lostEmitted {
			lostEmitted = true
			reason := fmt.Sprintf("jack status 0x%x", status)
			if status == 0 {
				reason = "jack device lost"
			}
			m.emit(Event{Kind: EventDeviceLost, Reason: reason})
		}
		if resync && !resetEmitted {
			resetEmitted = true
			rate := m.handle.resetSampleRate()
			reason := "jack sample rate changed"
			if rate > 0 {
				reason = fmt.Sprintf("jack sample rate changed to %d", rate)
			}
			m.emit(Event{Kind: EventDeviceReset, Reason: reason, SampleRate: rate})
		}
	}

	for {
		select {
		case <-ctx.Done():
			// Drain any final count so both the operator and the
			// cumulative counter see what we missed just before shutdown.
			if n := m.handle.readUnderruns(); n > 0 {
				m.total.Add(n)
				if m.logger != nil {
					m.logger.Warn("jack underrun",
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
					m.logger.Warn("jack underrun",
						"module", m.name, "count", n)
				}
			}
		}
	}
}

// Done returns the channel closed when the monitor goroutine exits.
// Sink.Close waits on it after cancelling the monitor ctx.
func (m *monitor) Done() <-chan struct{} { return m.done }

// Underruns returns the cumulative count of JACK RT underruns drained by
// the monitor since Open (including the final shutdown drain once Done is
// closed). Safe for concurrent calls and allocation-free.
func (m *monitor) Underruns() uint64 {
	if m == nil {
		return 0
	}
	return m.total.Load()
}
