//go:build !espeak_ng_real

package main

import (
	"encoding/binary"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	apitypes "voicego/pkg/api/types"
)

// defaultBackend selects the stub at build time. The espeak_ng_real build
// replaces this with the libespeak-ng-backed backend (backend_real.go).
func defaultBackend(logger *slog.Logger) backend {
	return newStubBackend(logger)
}

// stubSampleRate is the native rate the stub claims, matching espeak-ng's real
// 22050 Hz so the AudioChunk rate stamping + chunk sizing match the real path.
const stubSampleRate = 22050

// stubBackend is a pure-Go fake espeak-ng backend for the default build (no
// espeak_ng_real tag) so the binary builds + tests in CI WITHOUT libespeak-ng.
// It emits a low-amplitude sine at stubSampleRate (audible-but-quiet so a manual
// run produces a tone, not silence) and mirrors libespeak-ng's threading +
// backpressure contract:
//
//   - synth() returns a per-request handle fed by a "producer" goroutine
//     simulating espeak-ng's internal synth thread.
//   - The producer writes deterministic PCM in batches, applying backpressure
//     (blocks while the buffer is full) — the stub mirror of espeak-ng's worker
//     blocking in voicego_rb_write_blocking.
//   - It queues INDEX MARK events at the start of synth so default-build tests
//     exercise the mark plumbing.
//   - synchronize() blocks until the producer set eos or was cancelled.
//   - cancel() flips a flag + pokes the producer.
type stubBackend struct {
	logger *slog.Logger

	mu          sync.Mutex
	initialized bool
	voices      []voiceInfo

	// bytesPerSynth / chunks / chunkInterval shape the producer's emit pattern.
	bytesPerSynth int
	chunks        int
	chunkInterval time.Duration

	// marks queued at the start of each synth (INDEX MARK simulation). Tests set
	// it via setMarks.
	marks []markEvent

	// synthErr / voiceErr injected for the error paths (tests).
	synthErr error
	voiceErr error

	// setPunctuationErr / setCapitalsErr injected for the cache-retry error
	// path (tests). Cleared by the test before the retry request.
	setPunctuationErr error
	setCapitalsErr    error

	// synthStatusErr, when non-nil, is consumed by the NEXT synth: the producer
	// completes immediately with this non-OK native synth status (no callback
	// completion), marking EOS. Models a rejected/malformed C synth whose
	// synchronous status is non-OK; synchronize returns the same error.
	synthStatusErr error

	active     *stubHandle
	activeDone chan struct{}

	// call counters for tests/diagnostics.
	synthCalls    atomic.Uint64
	cancelCalls   atomic.Uint64
	setVoiceCalls atomic.Uint64
	setParamCalls atomic.Uint64

	// setVoiceLastName captures the most recent argument handed to setVoice.
	// Tests assert against this to pin which token (BCP-47 lang code vs voice
	// display name) the engine actually forwards to the C API — the lever
	// behind the silent-synth bug. Read under mu.
	setVoiceLastName string

	// produceZeroFramesNext, when set, makes the NEXT synth's producer emit
	// zero PCM bytes (mark eos immediately) so the consume() zero-frames guard
	// can be pinned in test. Cleared after one synth.
	produceZeroFramesNext atomic.Bool

	// produceSilentFramesNext, when set, makes the NEXT synth's producer emit
	// non-zero PCM bytes that are all zero-valued S16 samples — modelling the
	// libespeak-ng-1.52 silent-PCM corruption mode where the engine produces
	// real-length WAV data but every sample is silence. Cleared after one
	// synth. Sibling of produceZeroFramesNext, but exercises the AMPLITUDE-
	// based silence guard (consume() detects max|sample| < threshold) rather
	// than the byte-count guard.
	produceSilentFramesNext atomic.Bool

	// voiceChangeCount counts setVoice calls whose argument differs from the
	// previous one (the only ones that incur the Terminate+Initialize cycle
	// in the real backend). Tests assert this transitions exactly N times
	// across a sequence of setVoice("ru"), setVoice("en"), setVoice("en"),
	// setVoice("ru") so the cheap-fix re-init is observable in the stub
	// without linking libespeak-ng. Read with .Load(), reset is not exposed.
	voiceChangeCount atomic.Uint64
	// voiceChangeLast holds the previous setVoice argument so voiceChangeCount
	// can increment only on transitions. Guarded by mu.
	voiceChangeLast string

	// lastSetVoiceTID / lastSetParamsTID / lastSynthTID capture the
	// syscall.Gettid() of the goroutine that executed the respective backend
	// hook. The thread-confinement test asserts they all match — if any
	// libespeak-ng-touching path drifts off the executor's pinned thread,
	// these diverge and the test fails loudly. Linux-only (syscall.Gettid
	// is Linux); this whole stack is Linux-only per project CLAUDE.md.
	lastSetVoiceTID  atomic.Int64
	lastSetParamsTID atomic.Int64
	lastSynthTID     atomic.Int64

	// lastPunctuation / lastCapitals / lastParams / lastVoiceSelection record
	// the effective per-request values applied by the engine so unit tests can
	// assert the mapping without linking libespeak-ng. Guarded by mu.
	lastPunctuation    int
	lastCapitals       int
	lastParams         nativeParams
	lastVoiceSelection voiceSelection
	lastSynthText      string
	lastSynthSSML      bool
}

func newStubBackend(logger *slog.Logger) *stubBackend {
	if logger == nil {
		logger = slog.Default()
	}
	return &stubBackend{
		logger:        logger,
		bytesPerSynth: 4 * 1024, // ~93 ms @ 22050 mono S16LE
		chunks:        4,
		chunkInterval: 1 * time.Millisecond,
		voices: []voiceInfo{
			// Mirror the SHAPE of espeak-ng's real catalogue: internal voice
			// names distinct from wire language codes (the Phase-4 lesson).
			{Name: "default", Language: "en", Gender: "male"},
			{Name: "english-us", Language: "en-US", Gender: "male"},
			{Name: "russian", Language: "ru", Gender: "male"},
			{Name: "german", Language: "de", Gender: "male"},
		},
	}
}

func (b *stubBackend) init(buflenMS int, voiceDataPath string) (int, error) {
	_ = buflenMS
	_ = voiceDataPath
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.initialized {
		return 0, fmt.Errorf("%w: init called twice", ErrEspeakInit)
	}
	b.initialized = true
	return stubSampleRate, nil
}

// setVariantPolicy is a no-op on the stub: the stub's voice list is a fixed
// 4-entry hand-crafted catalog (no !v/ overlays to filter), so the curated/full
// distinction has no effect on its output. The hook satisfies the backend
// interface so the engine wires identically on both build tags; tests pin the
// real-backend filter via filterCuratedVariants directly in variants_test.go.
func (b *stubBackend) setVariantPolicy(_ bool) {}

func (b *stubBackend) terminate() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.initialized = false
	return nil
}

func (b *stubBackend) version() string { return "espeak-ng stub 1.52.0" }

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

func (b *stubBackend) setVoice(name string) error {
	b.setVoiceCalls.Add(1)
	b.lastSetVoiceTID.Store(int64(syscall.Gettid()))
	b.mu.Lock()
	defer b.mu.Unlock()
	// Mirror the real backend's "Terminate+Initialize on voice change" lever:
	// count only transitions (name != last). The first call always counts as
	// a transition (last starts ""). This lets tests pin Stage-1 behaviour
	// (re-init exactly when the requested voice changes) without libespeak-ng.
	if name != "" && name != b.voiceChangeLast {
		b.voiceChangeCount.Add(1)
		b.voiceChangeLast = name
	}
	b.setVoiceLastName = name
	if b.voiceErr != nil {
		return b.voiceErr
	}
	if name == "" {
		return nil
	}
	wantLang := apitypes.NormalizeLanguageTag(name)
	for _, v := range b.voices {
		if v.Name == name || apitypes.NormalizeLanguageTag(v.Language) == wantLang {
			// Accept BOTH the engine-internal voice id ("russian"), the wire
			// language code ("ru" / "ru-RU") AND the espeak-native lower-case
			// token resolveVoice emits ("en-us" for canonical "en-US"). The
			// stub mirrors the real backend so the resolveVoice path does not
			// look like a "voice not found" miss in tests.
			return nil
		}
	}
	return fmt.Errorf("%w: %s", ErrVoiceNotFound, name)
}

// lastSetVoiceName returns the most recent argument handed to setVoice. Test
// helper consumed by the per-engine audio gate; exposed on the stub so tests
// can pin which token (BCP-47 lang vs voice display name) resolveVoice picks.
//
//nolint:unused // wired in via tests under !espeak_ng_real
func (b *stubBackend) lastSetVoiceName() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.setVoiceLastName
}

// lastModes / lastNativeParams / lastSelection / lastSynth capture the last
// applied per-request settings for unit tests.
func (b *stubBackend) lastModes() (punctuation, capitals int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lastPunctuation, b.lastCapitals
}

func (b *stubBackend) lastNativeParams() nativeParams {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lastParams
}

func (b *stubBackend) lastSelection() voiceSelection {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lastVoiceSelection
}

func (b *stubBackend) lastSynth() (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lastSynthText, b.lastSynthSSML
}

func (b *stubBackend) setParams(p nativeParams) error {
	b.setParamCalls.Add(1)
	b.lastSetParamsTID.Store(int64(syscall.Gettid()))
	b.mu.Lock()
	b.lastParams = p
	b.mu.Unlock()
	return nil
}

// prepare is the stub implementation of the batched-voice+params Submit. Drives
// the same setVoice + setParams accounting (counters, TID capture) as the
// individual methods so tests that look at setVoiceCalls / voiceChangeCount /
// setParamCalls observe identical behaviour regardless of which path the
// serializer took. This keeps the TID-confinement test (engine_threadfix_test)
// covering BOTH dispatch shapes.
func (b *stubBackend) prepare(sel voiceSelection, p nativeParams) error {
	b.mu.Lock()
	b.lastVoiceSelection = sel
	b.mu.Unlock()
	if sel.VoiceType != "" {
		if _, _, _, ok := mapVoiceType(sel.VoiceType); !ok {
			return fmt.Errorf("%w: type %s", ErrVoiceNotFound, sel.VoiceType)
		}
	} else {
		if err := b.setVoice(sel.Name); err != nil {
			return err
		}
	}
	return b.setParams(p)
}

func (b *stubBackend) setGap(_ int) error { return nil }
func (b *stubBackend) setPunctuation(mode int) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.setPunctuationErr != nil {
		return b.setPunctuationErr
	}
	b.lastPunctuation = mode
	return nil
}
func (b *stubBackend) setCapitals(mode int) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.setCapitalsErr != nil {
		return b.setCapitalsErr
	}
	b.lastCapitals = mode
	return nil
}

// synthTrace delegates to synth on the stub — the stub backend does not
// reach the C ringbuffer write path, so no first_pcm_callback milestone is
// produced. The Go-side trace stages (first_rb_read, first_write_pcm) still
// fire from consume() even on the stub.
func (b *stubBackend) synthTrace(text string, ssml bool, _ *traceCtx, _ *slog.Logger) (synthHandle, error) {
	return b.synth(text, ssml)
}

func (b *stubBackend) synth(text string, ssml bool) (synthHandle, error) {
	b.synthCalls.Add(1)
	b.lastSynthTID.Store(int64(syscall.Gettid()))
	b.mu.Lock()
	b.lastSynthText = text
	b.lastSynthSSML = ssml
	if b.synthErr != nil {
		err := b.synthErr
		b.mu.Unlock()
		return nil, err
	}
	h := newStubHandle(defaultRingbufferCap)
	h.marks = append(h.marks, b.marks...)
	b.active = h
	h.doneCh = make(chan struct{})
	b.activeDone = h.doneCh
	total := b.bytesPerSynth
	if total <= 0 {
		total = 1
	}
	chunks := b.chunks
	if chunks <= 0 {
		chunks = 1
	}
	interval := b.chunkInterval
	done := b.activeDone
	statusErr := b.synthStatusErr
	b.synthStatusErr = nil
	// One-shot zero-frames knob: simulate the libespeak-ng silent-synth bug for
	// the NEXT synth — the producer emits 0 PCM bytes and immediately marks
	// EOS so the consume() guard fires deterministically in test.
	if b.produceZeroFramesNext.Swap(false) {
		total = 0
	}
	// One-shot silent-frames knob: emit the configured byte count but with
	// every S16 sample == 0. This models the libespeak-ng-1.52 stateful
	// corruption mode where audio "happens" (non-zero PCM bytes flow) but
	// every sample is silence — the AMPLITUDE-based guard's target.
	silent := b.produceSilentFramesNext.Swap(false)
	b.mu.Unlock()

	// Producer goroutine — simulates espeak-ng's worker thread. Owner:
	// stubBackend. Stop: all chunks emitted + eos set, OR h.cancel() flips the
	// flag. Observation point: the for-loop. The deterministic PCM is a low sine
	// so a manual run is audible; tests only check shape/length.
	go b.producer(h, total, chunks, interval, done, silent, statusErr)
	return h, nil
}

func (b *stubBackend) producer(h *stubHandle, totalBytes, chunks int, interval time.Duration, doneCh chan<- struct{}, silent bool, statusErr error) {
	defer close(doneCh)
	defer h.markEOS()
	if statusErr != nil {
		// Non-OK native synth status: record it before the deferred eos store so
		// a consumer that wakes on eos observes the final status.
		h.setStatusErr(statusErr)
		return
	}
	chunkBytes := totalBytes / chunks
	if chunkBytes < 2 {
		chunkBytes = 2
	}
	chunkBytes &^= 1 // 2-byte (S16) aligned
	phase := 0
	remaining := totalBytes
	for i := 0; i < chunks && remaining > 0; i++ {
		if h.isCancelled() {
			return
		}
		emit := chunkBytes
		if i == chunks-1 || emit > remaining {
			emit = remaining
		}
		var buf []byte
		if silent {
			// Zero-valued samples — make() already zeroes the backing array,
			// so a plain make is the cheapest way to spell "silent PCM" here.
			buf = make([]byte, emit)
		} else {
			var next int
			buf, next = sineS16(phase, emit)
			phase = next
		}
		h.push(buf) // backpressure: blocks while full or until cancel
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
}

// sineS16 fills n bytes (rounded down to even) with a low-amplitude 440 Hz sine
// at stubSampleRate, continuing from phase samples. Returns the buffer + the
// next phase. Deterministic.
func sineS16(phase, n int) ([]byte, int) {
	n &^= 1
	samples := n / 2
	const amp = 2000.0 // ~6% of full scale: quiet but audible
	const freq = 440.0
	buf := make([]byte, n)
	for i := 0; i < samples; i++ {
		t := float64(phase+i) / float64(stubSampleRate)
		v := int16(amp * math.Sin(2*math.Pi*freq*t))
		binary.LittleEndian.PutUint16(buf[i*2:], uint16(v))
	}
	return buf, phase + samples
}

func (b *stubBackend) synchronize() error {
	b.mu.Lock()
	doneCh := b.activeDone
	h := b.active
	b.mu.Unlock()
	if doneCh != nil {
		<-doneCh
	}
	if h != nil {
		return h.statusErr()
	}
	return nil
}

func (b *stubBackend) cancel() error {
	b.cancelCalls.Add(1)
	b.mu.Lock()
	h := b.active
	b.mu.Unlock()
	if h != nil {
		h.cancel()
	}
	return nil
}

func (b *stubBackend) release(h synthHandle) {
	if sh, ok := h.(*stubHandle); ok {
		sh.cancel() // unblock a parked producer before teardown
	}
	b.mu.Lock()
	if b.active == h {
		b.active = nil
		b.activeDone = nil
	}
	b.mu.Unlock()
}

// setMarks configures the INDEX MARK events queued per synth (test hook).
func (b *stubBackend) setMarks(marks []markEvent) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.marks = append([]markEvent(nil), marks...)
}

// stubHandle implements synthHandle as a bounded byte queue + eos atomic,
// modelling the C SPSC ringbuffer's BACKPRESSURE: push() (producer) blocks while
// full until read() (consumer) frees space, OR cancel fires. It carries a small
// mark queue mirroring the C bounded mark queue.
type stubHandle struct {
	mu         sync.Mutex
	notFull    *sync.Cond
	buf        []byte
	cap        int
	eosFlag    atomic.Bool
	cancelFlag atomic.Bool
	cancelCh   chan struct{}
	droppedCnt atomic.Uint64
	marks      []markEvent
	doneCh     chan struct{}
	statusErrV error
}

func newStubHandle(capBytes int) *stubHandle {
	if capBytes <= 0 {
		capBytes = defaultRingbufferCap
	}
	h := &stubHandle{
		buf:      make([]byte, 0, capBytes),
		cap:      capBytes,
		cancelCh: make(chan struct{}),
	}
	h.notFull = sync.NewCond(&h.mu)
	return h
}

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
		h.notFull.Signal()
	}
	return n
}

func (h *stubHandle) eos() bool { return h.eosFlag.Load() }

func (h *stubHandle) empty() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.buf) == 0
}

func (h *stubHandle) dropped() uint64 { return h.droppedCnt.Load() }

func (h *stubHandle) popMark() (markEvent, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.marks) == 0 {
		return markEvent{}, false
	}
	m := h.marks[0]
	h.marks = h.marks[1:]
	return m, true
}

func (h *stubHandle) markEOS() { h.eosFlag.Store(true) }

func (h *stubHandle) setStatusErr(err error) {
	h.mu.Lock()
	h.statusErrV = err
	h.mu.Unlock()
}

func (h *stubHandle) statusErr() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.statusErrV
}

func (h *stubHandle) statusDone() <-chan struct{} { return h.doneCh }

func (h *stubHandle) cancel() {
	if h.cancelFlag.CompareAndSwap(false, true) {
		close(h.cancelCh)
		h.mu.Lock()
		h.notFull.Broadcast()
		h.mu.Unlock()
	}
}

func (h *stubHandle) isCancelled() bool { return h.cancelFlag.Load() }
