//go:build !espeak_real

package espeak

import (
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

// defaultBackend selects the stub at build time. The espeak_real
// build replaces this with the libespeak-backed backend (see
// backend_espeak.go).
func defaultBackend(logger *slog.Logger) backend {
	return newStubBackend(logger)
}

// stubBackend is a pure-Go fake espeak backend used by the default
// build (no `espeak_real` tag). It mimics libespeak's threading
// contract:
//
//   - synth() returns a per-request handle whose ringbuffer is fed by
//     a dedicated "producer" goroutine simulating espeak's internal
//     synth thread.
//   - The producer emits deterministic PCM (a zero buffer by default)
//     in numChunks slices over totalDur wall time, then sets eos.
//   - synchronize() blocks until the producer has either set eos or
//     been cancelled.
//   - cancel() flips a flag and pokes the producer's stopCh.
//
// Tests reach in via the stubBackend pointer the engine factory
// exposes to configure burst patterns, voice catalogues, and
// per-method call counters used by the test plan in
// DESIGN_PHASE2.md §8.1.
type stubBackend struct {
	logger *slog.Logger

	mu              sync.Mutex
	initialized     bool
	terminated      bool
	voices          []voiceInfo
	bytesPerSynth   int           // total bytes the producer emits per synth call
	ringCap         int           // bounded buffer capacity of each handle; 0 → defaultRingbufferCap
	chunks          int           // number of chunks the producer splits bytesPerSynth into
	chunkInterval   time.Duration // wall-time spacing between chunks
	postChunkEOSDur time.Duration // delay between last chunk and eos signal
	synthErr        error         // if non-nil, synth() returns this and skips producer
	voiceErr        error         // if non-nil, setVoice returns this for every call

	// call counters — read by tests via the package-internal
	// helpers in espeak_test.go.
	initCalls      atomic.Uint64
	terminateCalls atomic.Uint64
	setVoiceCalls  atomic.Uint64

	// lastVoiceMu guards lastVoice. Reading + writing a string
	// pointer via atomic.Pointer would force a per-call alloc to
	// box the string; the mutex avoids that on the bench's
	// hot path.
	lastVoiceMu sync.Mutex
	lastVoice   string

	setParamsCalls   atomic.Uint64
	synthCalls       atomic.Uint64
	synchronizeCalls atomic.Uint64
	cancelCalls      atomic.Uint64
	releaseCalls     atomic.Uint64
	concurrentSynth  atomic.Int32

	// active is the currently-running handle (one at a time per the
	// serializer contract). nil when idle.
	active     *stubHandle
	activeDone chan struct{}

	// lastDropped records the dropped-byte count of the most recently
	// released handle. Tests read it to assert no truncation on the
	// normal path (must be 0) and to confirm post-cancel abandonment is
	// accounted. Recorded in release() because the handle is otherwise
	// unreachable once active is cleared.
	lastDropped atomic.Uint64

	// windowOpen tracks whether a synth window is currently open at
	// the backend seam: set true on synth() entry, false on
	// synchronize() return. The serializer holds e.mu across
	// synth→synchronize, so at most one window is open at a time and
	// these stores are not racy at the engine level. cancel() reads
	// windowOpen to record whether it landed inside a window. We use
	// atomics so the watchdog's cancel() observation is race-clean
	// for `go test -race`.
	//
	// windowGen is bumped on each synth() so a test can correlate a
	// cancel with the generation of the window it (in)validly hit.
	windowOpen atomic.Bool
	windowGen  atomic.Uint64

	// cancelOutsideWindow counts cancel() calls that landed while NO
	// synth window was open. This is the exact bug the generation
	// guard prevents: a stale watchdog firing cancel after its
	// request's synth window closed. A correct engine keeps this 0.
	cancelOutsideWindow atomic.Uint64

	// lastCancelGen records the windowGen observed by the most recent
	// cancel() that landed inside an open window. Tests use it to
	// assert the cancel hit the SAME request that was in flight.
	lastCancelGen atomic.Uint64
}

// newStubBackend constructs a stubBackend with safe defaults: a tiny
// voice list and a deterministic emit pattern that produces a few
// chunks over ~5 ms. Tests adjust these via the configuration
// helpers in espeak_test.go.
func newStubBackend(logger *slog.Logger) *stubBackend {
	if logger == nil {
		logger = slog.Default()
	}
	return &stubBackend{
		logger:          logger,
		bytesPerSynth:   4 * 1024, // ~93 ms at 22050 mono S16LE
		chunks:          4,
		chunkInterval:   1 * time.Millisecond,
		postChunkEOSDur: 1 * time.Millisecond,
		voices: []voiceInfo{
			{Name: "en", Language: "en", Gender: "male"},
			{Name: "en-us", Language: "en-US", Gender: "male"},
			{Name: "ru", Language: "ru", Gender: "female"},
			{Name: "de", Language: "de", Gender: "male"},
		},
	}
}

func (b *stubBackend) init(buflenMS int, voiceDataPath string) error {
	_ = buflenMS
	_ = voiceDataPath
	b.initCalls.Add(1)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.initialized {
		return fmt.Errorf("%w: init called twice", ErrEspeakInit)
	}
	b.initialized = true
	return nil
}

func (b *stubBackend) terminate() error {
	b.terminateCalls.Add(1)
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.initialized {
		return nil
	}
	b.terminated = true
	b.initialized = false
	return nil
}

func (b *stubBackend) listVoices(lang string) ([]voiceInfo, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if lang == "" {
		out := make([]voiceInfo, len(b.voices))
		copy(out, b.voices)
		return out, nil
	}
	out := make([]voiceInfo, 0, len(b.voices))
	for _, v := range b.voices {
		if v.Language == lang {
			out = append(out, v)
		}
	}
	return out, nil
}

// markWindowOpen / markWindowClose are the cancelObserver hooks the
// engine drives from armCancel/disarmCancel (under cancelMu). They
// make the stub's notion of "synth window open" IDENTICAL to the
// engine's cancel-guard window [armCancel, disarmCancel], so a test
// observing a cancel() while windowOpen == false detects exactly the
// stale-watchdog regression (espeak heap corruption on real hardware).
//
// Driving the window from the engine guard — rather than from
// setVoice/synth/synchronize — is what makes the boundary exact: the
// guard window is the authority on when backend.cancel may legally
// fire, so the observation must use the same boundary.
func (b *stubBackend) markWindowOpen() {
	b.windowGen.Add(1)
	b.windowOpen.Store(true)
}

func (b *stubBackend) markWindowClose() {
	b.windowOpen.Store(false)
}

func (b *stubBackend) setVoice(name string) error {
	b.setVoiceCalls.Add(1)
	b.lastVoiceMu.Lock()
	b.lastVoice = name
	b.lastVoiceMu.Unlock()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.voiceErr != nil {
		return b.voiceErr
	}
	if name == "" {
		// SetVoiceByName "" is allowed (clears the selection); no
		// catalogue lookup needed.
		return nil
	}
	for _, v := range b.voices {
		if v.Name == name {
			return nil
		}
	}
	return fmt.Errorf("%w: %s", ErrVoiceNotFound, name)
}

func (b *stubBackend) setParams(rate, pitch, volume int) error {
	_ = rate
	_ = pitch
	_ = volume
	b.setParamsCalls.Add(1)
	return nil
}

func (b *stubBackend) synth(text string) (synthHandle, error) {
	_ = text
	b.synthCalls.Add(1)
	if n := b.concurrentSynth.Add(1); n > 1 {
		// Two synths overlapping inside the serializer's critical
		// section means the engine violated the §2.7 invariant.
		// Surface loudly via a counter the tests check, but do not
		// reject — the engine's mutex is supposed to make this
		// impossible.
		b.logger.Warn("stub: concurrent synth detected", "n", n)
	}
	b.mu.Lock()
	if b.synthErr != nil {
		err := b.synthErr
		b.mu.Unlock()
		b.concurrentSynth.Add(-1)
		return nil, err
	}
	// The bounded buffer is a FIXED small ringbuffer (defaultRingbufferCap
	// by default), independent of bytesPerSynth — exactly like the real C
	// ringbuffer. A large bytesPerSynth with this small cap is what forces
	// the producer to apply backpressure, mirroring espeak's
	// faster-than-realtime worker against a realtime-paced consumer.
	ringCap := b.ringCap
	if ringCap <= 0 {
		ringCap = defaultRingbufferCap
	}
	h := newStubHandle(ringCap)
	b.active = h
	b.activeDone = make(chan struct{})
	bytes := b.bytesPerSynth
	chunks := b.chunks
	interval := b.chunkInterval
	postEOS := b.postChunkEOSDur
	done := b.activeDone
	b.mu.Unlock()
	// Producer goroutine — simulates espeak's internal synth thread.
	// Owner: stubBackend. Stop: (a) all chunks emitted + eos set,
	// or (b) h.cancelFlag flipped by cancel(). Observation point:
	// for-loop inside producer.
	go b.producer(h, bytes, chunks, interval, postEOS, done)
	return h, nil
}

// producer drives the stub handle's ringbuffer. Each iteration
// writes one chunk's worth of bytes; the loop terminates on cancel
// or when all chunks have been emitted. push() applies backpressure,
// so when the consumer is slower than the producer this goroutine
// blocks inside push() — the stub mirror of espeak's worker blocking in
// voicego_rb_write_blocking.
func (b *stubBackend) producer(h *stubHandle, totalBytes, chunks int,
	interval, postEOS time.Duration, doneCh chan<- struct{}) {
	defer close(doneCh)
	defer h.markEOS()
	if chunks <= 0 {
		return
	}
	chunkSize := totalBytes / chunks
	if chunkSize <= 0 {
		chunkSize = 1
	}
	remaining := totalBytes
	for i := 0; i < chunks; i++ {
		if h.isCancelled() {
			return
		}
		emit := chunkSize
		if i == chunks-1 {
			emit = remaining
		}
		if emit > remaining {
			emit = remaining
		}
		// Synthesize "PCM": a deterministic per-chunk pattern so tests
		// can recognise the bytes if they want to. The push() applies
		// backpressure — when the consumer is slower this blocks here.
		buf := make([]byte, emit)
		for j := range buf {
			buf[j] = byte(j & 0xff)
		}
		h.push(buf)
		remaining -= emit
		if remaining <= 0 {
			break
		}
		select {
		case <-time.After(interval):
		case <-h.cancelCh:
			return
		}
	}
	if postEOS > 0 {
		select {
		case <-time.After(postEOS):
		case <-h.cancelCh:
			return
		}
	}
}

func (b *stubBackend) synchronize() error {
	b.synchronizeCalls.Add(1)
	b.mu.Lock()
	doneCh := b.activeDone
	b.mu.Unlock()
	if doneCh != nil {
		<-doneCh
	}
	return nil
}

func (b *stubBackend) cancel() error {
	b.cancelCalls.Add(1)
	// Record where this cancel landed RELATIVE to the synth window.
	// The engine's generation guard must ensure cancel() only ever
	// fires while the in-flight request's window is open; if it ever
	// fires with windowOpen == false, that is a stale-watchdog cancel
	// (the exact bug → espeak heap corruption on real hardware).
	if b.windowOpen.Load() {
		b.lastCancelGen.Store(b.windowGen.Load())
	} else {
		b.cancelOutsideWindow.Add(1)
	}
	b.mu.Lock()
	h := b.active
	b.mu.Unlock()
	if h != nil {
		h.cancel()
	}
	return nil
}

func (b *stubBackend) release(h synthHandle) {
	b.releaseCalls.Add(1)
	b.concurrentSynth.Add(-1)
	// Teardown safety mirroring the real backend's release(): set the
	// cancel flag so a producer goroutine still blocked in push()
	// (consumer stopped while producer parked on backpressure) breaks
	// out instead of leaking. In the normal flow release() runs only
	// after synchronize() returned (producer done), so this is
	// redundant — belt-and-suspenders for the consumer-stop path.
	if sh, ok := h.(*stubHandle); ok {
		b.lastDropped.Store(sh.dropped())
		sh.cancel()
	}
	b.mu.Lock()
	if b.active == h {
		b.active = nil
		b.activeDone = nil
	}
	b.mu.Unlock()
	// Drop our reference; the underlying buffer is GC'd.
}

// stubHandle implements synthHandle for the stub backend. It is a
// bounded byte queue guarded by a mutex plus an eos atomic, modelling
// the C SPSC ringbuffer's BACKPRESSURE semantics: push() (the producer)
// blocks while the buffer is full until read() (the consumer) frees
// space, OR the cancel flag fires. This mirrors
// voicego_rb_write_blocking so the default-build regression tests
// exercise the exact pacing the real backend relies on — no
// truncation on the normal path, prompt break-out on cancel.
//
// The real backend uses the C SPSC ringbuffer + nanosleep spin instead;
// here we use a sync.Cond signalled by read() so the test producer
// blocks deterministically without burning CPU under -race.
type stubHandle struct {
	mu         sync.Mutex
	notFull    *sync.Cond // signalled by read() when it frees space
	buf        []byte
	eosFlag    atomic.Bool
	cancelFlag atomic.Bool
	cancelCh   chan struct{}
	cap        int
	droppedCnt atomic.Uint64
}

func newStubHandle(cap int) *stubHandle {
	if cap <= 0 {
		cap = defaultRingbufferCap
	}
	h := &stubHandle{
		buf:      make([]byte, 0, cap),
		cap:      cap,
		cancelCh: make(chan struct{}),
	}
	h.notFull = sync.NewCond(&h.mu)
	return h
}

// push writes ALL of b into the bounded buffer, applying backpressure:
// it copies what fits, then waits (on notFull, signalled by read) for
// the consumer to free space, looping until every byte is accepted OR
// the cancel flag fires. On cancel it abandons the remainder and counts
// it in droppedCnt — the post-cancel "dropped" semantics matching the C
// ringbuffer. On the normal path droppedCnt stays 0.
//
// This is the SPSC-producer mirror of voicego_rb_write_blocking; the
// stub producer goroutine is the sole caller.
func (h *stubHandle) push(b []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	written := 0
	for written < len(b) {
		if h.cancelFlag.Load() {
			h.droppedCnt.Add(uint64(len(b) - written))
			return
		}
		free := h.cap - len(h.buf)
		if free <= 0 {
			// Buffer full — wait for the consumer to drain. read()
			// (or cancel()) signals notFull. Cond.Wait releases h.mu
			// while parked, matching the C side's "block until tail
			// advances".
			h.notFull.Wait()
			continue
		}
		take := len(b) - written
		if take > free {
			take = free
		}
		h.buf = append(h.buf, b[written:written+take]...)
		written += take
	}
}

func (h *stubHandle) read(dst []byte) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := copy(dst, h.buf)
	if n > 0 {
		h.buf = h.buf[n:]
		// Freed space — wake a producer blocked in push().
		h.notFull.Signal()
	}
	return n
}

func (h *stubHandle) eos() bool {
	return h.eosFlag.Load()
}

func (h *stubHandle) empty() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.buf) == 0
}

func (h *stubHandle) dropped() uint64 {
	return h.droppedCnt.Load()
}

func (h *stubHandle) markEOS() {
	h.eosFlag.Store(true)
}

func (h *stubHandle) cancel() {
	if h.cancelFlag.CompareAndSwap(false, true) {
		close(h.cancelCh)
		// Wake a producer blocked in push() so it observes the cancel
		// flag and breaks out — the stub mirror of
		// voicego_rb_set_cancelled unblocking a callback parked in the
		// backpressure wait. Broadcast (not Signal) so we never leave a
		// producer parked if read() is no longer running.
		h.mu.Lock()
		h.notFull.Broadcast()
		h.mu.Unlock()
	}
}

func (h *stubHandle) isCancelled() bool {
	return h.cancelFlag.Load()
}
