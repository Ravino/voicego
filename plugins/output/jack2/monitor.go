package jack2

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"
)

// monitorInterval is the cadence at which the monitor goroutine drains
// the C-side underrun counter. 250 ms is the architect §4.7 setting:
// fast enough to surface XRUNs while the operator's diagnosing audio
// hiccups, slow enough to avoid spinning the scheduler.
const monitorInterval = 250 * time.Millisecond

// monitor is the Sink's underrun-counter scraper goroutine. It reads
// readUnderruns every monitorInterval; non-zero deltas log at WARN.
// One per opened Sink.
//
// Lifecycle (DESIGN_PHASE2.md §6 row 6):
//   - Spawned by Plugin.Open right after the writer.
//   - Owner: the jack2Sink instance returned by Plugin.Open.
//   - Stop: Sink.Close cancels monitorCtx; the goroutine observes
//     ctx.Done in its select and exits. The monitor's done chan is
//     closed; Sink.Close waits on it before returning so we don't
//     leak the goroutine past Close.
//   - Observation point: monitor's for-select loop.
type monitor struct {
	handle jackHandle
	logger *slog.Logger
	name   string

	// total accumulates every non-zero delta drained from
	// readUnderruns (periodic ticks + final shutdown drain). It is the
	// cumulative count exposed by jack2Sink/APIPlugin Underruns(); read
	// concurrently by the diagnostics poller, so atomic.
	total atomic.Uint64

	done chan struct{}
}

func newMonitor(handle jackHandle, logger *slog.Logger, clientName string) *monitor {
	return &monitor{
		handle: handle,
		logger: logger,
		name:   clientName,
		done:   make(chan struct{}),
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

func (m *monitor) run(ctx context.Context) {
	defer close(m.done)
	t := time.NewTicker(monitorInterval)
	defer t.Stop()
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
		case <-t.C:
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
