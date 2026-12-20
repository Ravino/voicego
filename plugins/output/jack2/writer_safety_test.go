package jack2

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"voicego/internal/sink"
)

// safetyFakeResampler is an identity resampler for writer-level tests: it
// copies the input samples to the output and emits no flush tail.
type safetyFakeResampler struct {
	closeOnce sync.Once
}

func (r *safetyFakeResampler) process(in []int16, out []float32, endOfInput bool) (int, error) {
	if len(in) == 0 {
		return 0, nil
	}
	n := len(in)
	if n > len(out) {
		n = len(out)
	}
	for i := 0; i < n; i++ {
		out[i] = float32(in[i]) / 32768
	}
	return n, nil
}
func (r *safetyFakeResampler) setInputRate(int) {}
func (r *safetyFakeResampler) reset()           {}
func (r *safetyFakeResampler) close()           { r.closeOnce.Do(func() {}) }

// safetyFakeHandle models a JACK handle whose RT consumer ticks once per
// period. It records active transitions and counts underruns exactly like the
// real callback: while active, a short read (including an empty ring) counts
// one underrun; while inactive, residual bytes are discarded with no count.
type safetyFakeHandle struct {
	period int
	rate   int
	ach    sink.AchievedParams

	mu       sync.Mutex
	ring     []byte
	events   []safetyActiveEvent
	closed   bool
	stop     chan struct{}
	done     chan struct{}
	closeOne sync.Once

	active    atomic.Bool
	paused    atomic.Bool
	underruns atomic.Uint64
}

type safetyActiveEvent struct {
	active bool
	at     time.Time
}

func newSafetyFakeHandle(period, rate int) *safetyFakeHandle {
	h := &safetyFakeHandle{
		period: period,
		rate:   rate,
		ach: sink.AchievedParams{
			PeriodFrames: period,
			BufferFrames: period * 3,
			SampleRate:   rate,
			Channels:     2,
		},
		stop: make(chan struct{}),
		done: make(chan struct{}),
	}
	go h.rtLoop()
	return h
}

func (h *safetyFakeHandle) rtLoop() {
	defer close(h.done)
	period := time.Duration(h.period) * time.Second / time.Duration(h.rate)
	if period <= 0 {
		period = time.Millisecond
	}
	t := time.NewTicker(period)
	defer t.Stop()
	want := h.period * stereoBytesPerFrame
	for {
		select {
		case <-h.stop:
			return
		case <-t.C:
			h.mu.Lock()
			have := len(h.ring)
			active := h.active.Load()
			if !active {
				h.ring = h.ring[:0]
				h.mu.Unlock()
				continue
			}
			if h.paused.Load() {
				h.mu.Unlock()
				continue
			}
			take := want
			if take > have {
				take = have
				h.underruns.Add(1)
			}
			h.ring = h.ring[take:]
			h.mu.Unlock()
		}
	}
}

func (h *safetyFakeHandle) writeStereo(stereo []byte) int {
	if len(stereo) == 0 {
		return 0
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return 0
	}
	h.ring = append(h.ring, stereo...)
	h.mu.Unlock()
	return len(stereo)
}

func (h *safetyFakeHandle) writeSpace() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return 1 << 22
}

func (h *safetyFakeHandle) readSpace() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.ring)
}

func (h *safetyFakeHandle) periodSleep() int64 {
	return int64(time.Second) * int64(h.period) / int64(h.rate)
}

func (h *safetyFakeHandle) setActive(active bool) {
	h.active.Store(active)
	h.mu.Lock()
	h.events = append(h.events, safetyActiveEvent{active: active, at: time.Now()})
	h.mu.Unlock()
}

func (h *safetyFakeHandle) setPaused(paused bool) {
	h.paused.Store(paused)
}

func (h *safetyFakeHandle) prefillSilence(frames int) int {
	if frames <= 0 {
		return 0
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return 0
	}
	h.ring = append(h.ring, make([]byte, frames*stereoBytesPerFrame)...)
	h.mu.Unlock()
	return frames
}

func (h *safetyFakeHandle) readUnderruns() uint64         { return h.underruns.Swap(0) }
func (h *safetyFakeHandle) achieved() sink.AchievedParams { return h.ach }
func (h *safetyFakeHandle) deviceStatus() (bool, bool, int) {
	return false, false, 0
}
func (h *safetyFakeHandle) resetSampleRate() int { return 0 }
func (h *safetyFakeHandle) close() error {
	h.closeOne.Do(func() {
		h.mu.Lock()
		h.closed = true
		h.mu.Unlock()
		close(h.stop)
		<-h.done
	})
	return nil
}

func (h *safetyFakeHandle) activeHistory() []safetyActiveEvent {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]safetyActiveEvent, len(h.events))
	copy(out, h.events)
	return out
}

func safetyTestLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

func submitSafetyCmd(w *writer, ctx context.Context, cmd *writeCmd) error {
	if cmd.done == nil {
		cmd.done = make(chan error, 1)
	}
	return w.submit(ctx, cmd)
}

// TestServeDrainClearsActiveBeforeTrailingWait is the CGT-9 regression:
// serveDrain must clear the RT active gate BEFORE the trailing-period wait,
// otherwise each empty period during that wait is counted as an underrun
// (~2 spurious WARNs per utterance). The fake RT consumer counts a short
// (including empty) read only while active.
func TestServeDrainClearsActiveBeforeTrailingWait(t *testing.T) {
	// 4800 frames @ 48 kHz = 100 ms period -> trailing wait = 200 ms.
	h := newSafetyFakeHandle(4800, 48000)
	w := newWriter(h, &safetyFakeResampler{}, safetyTestLogger(), 48000, 65536, 0)
	w.start()
	defer func() { _ = w.stop() }()

	// One period of engine PCM -> prefill (1 period) + body (1 period) = two
	// exact periods in the ring, so the RT consumer takes full periods only.
	pcm := make([]byte, 4800*2)
	ctx := context.Background()
	if err := submitSafetyCmd(w, ctx, &writeCmd{kind: cmdKindWrite, ctx: ctx, pcm: pcm}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := submitSafetyCmd(w, ctx, &writeCmd{kind: cmdKindDrain, ctx: ctx}); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	end := time.Now()

	var sawActive bool
	var firstClear time.Time
	for _, ev := range h.activeHistory() {
		if ev.active {
			sawActive = true
			continue
		}
		if sawActive && firstClear.IsZero() {
			firstClear = ev.at
		}
	}
	if firstClear.IsZero() {
		t.Fatal("writer never cleared the active gate")
	}
	if lead := end.Sub(firstClear); lead < 150*time.Millisecond {
		t.Fatalf("active gate cleared only %s before Drain returned; expected before the ~200ms trailing wait (CGT-9)", lead)
	}
	if n := h.underruns.Load(); n != 0 {
		t.Fatalf("clean utterance counted %d underruns, want 0 (tail underruns at active gate)", n)
	}
}

// TestStopConcurrentWithSubmitNoPanic is the CGT-10 regression: stop() must
// not close cmdCh while submit() may be sending on it (send-on-closed panic).
// Hammer concurrent submits racing stop across many iterations under -race.
func TestStopConcurrentWithSubmitNoPanic(t *testing.T) {
	const (
		iters   = 20
		workers = 8
		perWork = 25
	)
	pcm := make([]byte, 220*2)
	for iter := 0; iter < iters; iter++ {
		h := newSafetyFakeHandle(4800, 48000)
		w := newWriter(h, &safetyFakeResampler{}, safetyTestLogger(), 48000, 65536, 0)
		w.start()

		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make(chan error, workers*perWork)
		for g := 0; g < workers; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for i := 0; i < perWork; i++ {
					ctx := context.Background()
					cmd := &writeCmd{kind: cmdKindWrite, ctx: ctx, pcm: pcm, done: make(chan error, 1)}
					err := w.submit(ctx, cmd)
					if err != nil && !errors.Is(err, ErrSinkClosed) {
						errs <- err
						return
					}
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_ = w.stop()
		}()
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("iter %d: unexpected submit error during stop race: %v", iter, err)
		}
		if err := w.stop(); err != nil {
			t.Fatalf("iter %d: idempotent stop: %v", iter, err)
		}
	}
}

// TestSnapshotConcurrentWithWriter exercises Snapshot/NanScrubbed from another
// goroutine while the writer runs; -race catches any unsynchronised access.
func TestSnapshotConcurrentWithWriter(t *testing.T) {
	h := newSafetyFakeHandle(4800, 48000)
	w := newWriter(h, &safetyFakeResampler{}, safetyTestLogger(), 48000, 65536, 0)
	w.start()
	defer func() { _ = w.stop() }()

	pcm := make([]byte, 480*2)
	ctx := context.Background()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 50; i++ {
			_ = submitSafetyCmd(w, ctx, &writeCmd{kind: cmdKindWrite, ctx: ctx, pcm: pcm})
		}
	}()
	for {
		select {
		case <-done:
			_ = w.Snapshot()
			return
		default:
			_ = w.Snapshot()
			_ = w.nanScrubbed.Load()
		}
	}
}
