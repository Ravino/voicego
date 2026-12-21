package pipewire

import (
	"sync"
	"sync/atomic"
	"time"

	intsink "voicego/internal/sink"
)

// testFakeHandle is a minimal, manually-driven pipewireHandle used by the
// pipewire_real headless tests (and available to any build). It never touches
// libpipewire or a PipeWire daemon.
type testFakeHandle struct {
	mu         sync.Mutex
	capBytes   int
	pending    []byte
	frameBytes int
	period     int
	rate       int
	ach        intsink.AchievedParams
	closed     bool
	closeErr   error
	closeCalls int

	active    atomic.Bool
	paused    atomic.Bool
	draining  atomic.Bool
	underruns atomic.Uint64
	progress  atomic.Uint64

	lost    atomic.Bool
	status  atomic.Int32
	resync  atomic.Bool
	newRate atomic.Int32
}

func newTestFakeHandle(period, rate, frameBytes int) *testFakeHandle {
	return &testFakeHandle{
		capBytes:   period * frameBytes * 8,
		frameBytes: frameBytes,
		period:     period,
		rate:       rate,
		ach: intsink.AchievedParams{
			PeriodFrames:    period,
			BufferFrames:    period * 8,
			SampleRate:      rate,
			Channels:        2,
			BackendResample: false,
		},
	}
}

func (h *testFakeHandle) writePCM(pcm []byte) int {
	if len(pcm) == 0 {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return 0
	}
	free := h.capBytes - len(h.pending)
	if free <= 0 {
		return 0
	}
	n := len(pcm)
	if n > free {
		n = free
	}
	h.pending = append(h.pending, pcm[:n]...)
	return n
}

func (h *testFakeHandle) writeSpace() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return 0
	}
	return h.capBytes - len(h.pending)
}

func (h *testFakeHandle) readSpace() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.pending)
}

func (h *testFakeHandle) periodSleep() int64 {
	if h.rate <= 0 || h.period <= 0 {
		return int64(time.Millisecond)
	}
	return int64(time.Second) * int64(h.period) / int64(h.rate)
}

func (h *testFakeHandle) setActive(active bool) { h.active.Store(active) }
func (h *testFakeHandle) startStream(frames int) int {
	n := h.prefillSilence(frames)
	h.active.Store(true)
	return n
}
func (h *testFakeHandle) setPaused(paused bool)     { h.paused.Store(paused) }
func (h *testFakeHandle) setDraining(draining bool) { h.draining.Store(draining) }

func (h *testFakeHandle) prefillSilence(frames int) int {
	if frames <= 0 {
		return 0
	}
	want := frames * h.frameBytes
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return 0
	}
	free := h.capBytes - len(h.pending)
	if free <= 0 {
		return 0
	}
	n := want
	if n > free {
		n = free
	}
	n -= n % h.frameBytes
	if n <= 0 {
		return 0
	}
	h.pending = append(h.pending, make([]byte, n)...)
	return n / h.frameBytes
}

func (h *testFakeHandle) readUnderruns() uint64 { return h.underruns.Swap(0) }

func (h *testFakeHandle) rtProgress() uint64 { return h.progress.Load() }

func (h *testFakeHandle) achieved() intsink.AchievedParams { return h.ach }

func (h *testFakeHandle) deviceStatus() (bool, bool, int) {
	return h.lost.Load(), h.resync.Load(), int(h.status.Load())
}

func (h *testFakeHandle) resetSampleRate() int {
	if !h.resync.Load() {
		return 0
	}
	return int(h.newRate.Load())
}

func (h *testFakeHandle) close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil
	}
	h.closed = true
	h.closeCalls++
	return h.closeErr
}

func (h *testFakeHandle) injectLoss(code int) {
	h.status.Store(int32(code))
	h.lost.Store(true)
}

func (h *testFakeHandle) injectResync(rate int) {
	h.newRate.Store(int32(rate))
	h.resync.Store(true)
}

// consume removes up to n bytes from the simulated RT side.
func (h *testFakeHandle) consume(n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if n >= len(h.pending) {
		h.pending = h.pending[:0]
		return
	}
	h.pending = h.pending[n:]
}

func (h *testFakeHandle) pendingBytes() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.pending)
}
