//go:build !pipewire_real

package pipewire

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	intsink "voicego/internal/sink"
)

// probeBackend for the default (stub) build reports ErrUnavailable so an
// "auto" output chain never selects the simulated stream as if it were a real
// PipeWire sink. The stub Open remains usable for unit tests (mirroring the
// ALSA/JACK stubs).
func probeBackend(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return errUnavailable("pipewire backend not built (build with -tags pipewire_real)")
}

// stubBackend is a pure-Go simulated PipeWire stream satisfying
// pipewireHandle. It models the C SPSC ring + RT render gate (active/paused/
// underrun/idle-discard) and exposes test knobs mirroring the JACK stub.
type stubBackend struct {
	ach          intsink.AchievedParams
	cfg          extraConfig
	frameBytes   int
	periodFrames int

	mu          sync.Mutex
	ring        []byte
	ringCap     int
	head        int
	tail        int
	pending     int
	closed      bool
	pinned      bool
	drainBudget int64
	fastTick    bool

	writtenFr     atomic.Uint64
	underruns     atomic.Uint64
	rtProgressCtr atomic.Uint64
	// gate mirrors the C RT render gate: 0 inactive, 1 priming, 2 active.
	gate     atomic.Int32
	paused   atomic.Bool
	draining atomic.Bool

	idleDiscards atomic.Uint64

	drainStop chan struct{}
	drainDone chan struct{}

	lost       atomic.Bool
	lostStatus atomic.Int32
	resync     atomic.Bool
	resyncRate atomic.Int32
	closeErr   error

	logger *slog.Logger
}

// defaultOpenBackend is the build-tag-selected entry point. The default
// build returns the pure-Go simulated stream + linear resampler; the
// pipewire_real build (backend_pipewire.go) dlopens libpipewire-0.3.so.0 and
// links libsamplerate.
func defaultOpenBackend(ctx context.Context, cfg extraConfig, pcm intsink.PCMFormat, logger *slog.Logger) (pipewireHandle, resampler, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
	}
	period := cfg.periodFrames()
	frameBytes := cfg.Format.FrameBytes()
	ringCap := cfg.ringBytes()

	b := &stubBackend{
		ach: intsink.AchievedParams{
			PeriodFrames:    period,
			BufferFrames:    period * cfg.RingPeriods,
			SampleRate:      cfg.Rate,
			Channels:        2,
			BackendResample: false,
		},
		cfg:          cfg,
		frameBytes:   frameBytes,
		periodFrames: period,
		ring:         make([]byte, ringCap),
		ringCap:      ringCap,
		drainBudget:  -1,
		drainStop:    make(chan struct{}),
		drainDone:    make(chan struct{}),
		logger:       logger,
	}
	go b.simRT()

	r, err := newResampler(pcm.SampleRate, cfg.Rate, cfg.MaxChunkFrames)
	if err != nil {
		_ = b.close()
		return nil, nil, err
	}
	return b, r, nil
}

func (b *stubBackend) simRT() {
	defer close(b.drainDone)
	tick := time.Duration(b.periodFrames) * time.Second / time.Duration(b.ach.SampleRate)
	if tick < time.Millisecond {
		tick = time.Millisecond
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	curTick := tick
	for {
		select {
		case <-t.C:
			b.mu.Lock()
			if b.closed {
				b.mu.Unlock()
				return
			}
			wantTick := tick
			if b.fastTick {
				wantTick = time.Millisecond
			}
			if wantTick != curTick {
				curTick = wantTick
				t.Reset(curTick)
			}
			if b.pinned {
				b.mu.Unlock()
				continue
			}
			have := b.pending
			gate := b.gate.Load()
			paused := b.paused.Load()
			// Priming plays silence without touching the ring or counting an
			// underrun; paused freezes an active stream the same way.
			if gate == 1 || (gate == 2 && paused) {
				b.mu.Unlock()
				continue
			}
			fullWant := b.periodFrames * b.frameBytes
			want := fullWant
			if b.drainBudget >= 0 && int64(want) > b.drainBudget {
				want = int(b.drainBudget)
			}
			var take int
			switch {
			case gate == 0:
				take = have
				if have > 0 {
					b.idleDiscards.Add(1)
				}
			default:
				take = want
				if take > have {
					take = have
					if !b.draining.Load() {
						b.underruns.Add(1)
					}
				}
				// rtProgress mirrors the C render semantics: only callbacks
				// that actually consumed queued ring bytes advance it. Idle
				// discard, priming, paused and empty-ring callbacks do not.
				if take > 0 {
					b.rtProgressCtr.Add(1)
				}
			}
			if b.drainBudget >= 0 {
				b.drainBudget -= int64(take)
			}
			if take > 0 {
				b.tail = (b.tail + take) % b.ringCap
				b.pending -= take
			}
			b.mu.Unlock()
		case <-b.drainStop:
			return
		}
	}
}

func (b *stubBackend) writePCM(pcm []byte) int {
	if len(pcm) == 0 {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return 0
	}
	free := b.ringCap - b.pending
	if free <= 0 {
		return 0
	}
	n := min(free, len(pcm))
	first := min(n, b.ringCap-b.head)
	copy(b.ring[b.head:], pcm[:first])
	if first < n {
		copy(b.ring, pcm[first:n])
	}
	b.head = (b.head + n) % b.ringCap
	b.pending += n
	b.writtenFr.Add(uint64(n) / uint64(b.frameBytes))
	return n
}

func (b *stubBackend) writeSpace() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return 0
	}
	return b.ringCap - b.pending
}

func (b *stubBackend) readSpace() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pending
}

func (b *stubBackend) periodSleep() int64 {
	rate := b.ach.SampleRate
	if rate <= 0 {
		return int64(time.Millisecond)
	}
	return int64(time.Second) * int64(b.ach.PeriodFrames) / int64(rate)
}

func (b *stubBackend) setActive(active bool) {
	if active {
		b.gate.Store(2)
	} else {
		b.gate.Store(0)
	}
}

func (b *stubBackend) startStream(frames int) int {
	b.gate.Store(1)
	n := b.prefillSilence(frames)
	b.gate.Store(2)
	return n
}

func (b *stubBackend) setPaused(paused bool) { b.paused.Store(paused) }
func (b *stubBackend) setDraining(draining bool) {
	b.draining.Store(draining)
}

func (b *stubBackend) prefillSilence(frames int) int {
	if frames <= 0 {
		return 0
	}
	want := frames * b.frameBytes
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return 0
	}
	free := b.ringCap - b.pending
	if free <= 0 {
		return 0
	}
	n := min(free, want)
	n -= n % b.frameBytes
	if n <= 0 {
		return 0
	}
	first := min(n, b.ringCap-b.head)
	clear(b.ring[b.head : b.head+first])
	if first < n {
		clear(b.ring[:n-first])
	}
	b.head = (b.head + n) % b.ringCap
	b.pending += n
	b.writtenFr.Add(uint64(n) / uint64(b.frameBytes))
	return n / b.frameBytes
}

func (b *stubBackend) readUnderruns() uint64 { return b.underruns.Swap(0) }

func (b *stubBackend) rtProgress() uint64 { return b.rtProgressCtr.Load() }

func (b *stubBackend) achieved() intsink.AchievedParams { return b.ach }

func (b *stubBackend) deviceStatus() (lost bool, resync bool, status int) {
	return b.lost.Load(), b.resync.Load(), int(b.lostStatus.Load())
}

func (b *stubBackend) resetSampleRate() int {
	if !b.resync.Load() {
		return 0
	}
	return int(b.resyncRate.Load())
}

func (b *stubBackend) close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	closeErr := b.closeErr
	b.mu.Unlock()
	close(b.drainStop)
	<-b.drainDone
	if b.lost.Load() {
		return nil
	}
	return closeErr
}

// --- test-only knobs (mirroring the JACK stub) ---

func (b *stubBackend) injectDeviceLoss(code int) {
	b.lostStatus.Store(int32(code))
	b.lost.Store(true)
}

func (b *stubBackend) injectRateChange(rate int) {
	b.resyncRate.Store(int32(rate))
	b.resync.Store(true)
}

func (b *stubBackend) setCloseErr(err error) {
	b.mu.Lock()
	b.closeErr = err
	b.mu.Unlock()
}

func (b *stubBackend) setUnderruns(n uint64) { b.underruns.Store(n) }
func (b *stubBackend) activeFlag() bool      { return b.gate.Load() == 2 }
func (b *stubBackend) pausedFlag() bool      { return b.paused.Load() }

func (b *stubBackend) setPinned(pinned bool) {
	b.mu.Lock()
	b.pinned = pinned
	b.mu.Unlock()
}

func (b *stubBackend) idleDiscardCount() uint64 { return b.idleDiscards.Load() }

func (b *stubBackend) pendingBytes() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pending
}

func (b *stubBackend) setDrainBudget(frames int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if frames < 0 {
		b.drainBudget = -1
		return
	}
	b.drainBudget = frames * int64(b.frameBytes)
}

func (b *stubBackend) setFastTick(fast bool) {
	b.mu.Lock()
	b.fastTick = fast
	b.mu.Unlock()
}

func (b *stubBackend) writtenFrames() uint64 { return b.writtenFr.Load() }

// snapshotPending returns a copy of the currently queued ring bytes in FIFO
// order (test helper for format/encoding assertions).
func (b *stubBackend) snapshotPending() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]byte, b.pending)
	if b.pending == 0 {
		return out
	}
	first := min(b.pending, b.ringCap-b.tail)
	copy(out, b.ring[b.tail:b.tail+first])
	if first < b.pending {
		copy(out[first:], b.ring[:b.pending-first])
	}
	return out
}
