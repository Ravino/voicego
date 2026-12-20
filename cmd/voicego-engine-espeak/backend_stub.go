//go:build !espeak_real

package main

import (
	"encoding/binary"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"
	"time"

	apitypes "voicego/pkg/api/types"
)

// defaultBackend selects the stub at build time. The espeak_real build replaces
// this with the libespeak-backed backend (backend_real.go).
func defaultBackend(logger *slog.Logger) backend {
	return newStubBackend(logger)
}

// stubSampleRate is the native rate the stub claims, matching classic espeak's
// real 22050 Hz so the AudioChunk rate stamping + chunk sizing match the real
// path (and the same rate as espeak-ng — both are 22050).
const stubSampleRate = 22050

// stubBackend is a pure-Go fake classic-espeak backend for the default build (no
// espeak_real tag) so the binary builds + tests in CI WITHOUT libespeak. It
// emits a low-amplitude sine at stubSampleRate (audible-but-quiet so a manual run
// produces a tone, not silence) and mirrors classic libespeak's threading +
// backpressure contract:
//
//   - synth() returns a per-request handle fed by a "producer" goroutine
//     simulating espeak's internal synth thread.
//   - The producer writes deterministic PCM in batches, applying backpressure
//     (blocks while the buffer is full) — the stub mirror of espeak's worker
//     blocking in voicego_espeakc_write_blocking.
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

	// setPunctuationErr / setCapitalsErr / setRangeErr injected for the
	// cache-retry error path (tests).
	setPunctuationErr error
	setCapitalsErr    error
	setRangeErr       error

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

	// Per-request applied values recorded for unit tests (guarded by mu).
	lastPunctuation int
	lastCapitals    int
	lastRange       int
	lastParams      nativeParams
	lastVoiceType   string
	lastVoiceLang   string
	lastSynthText   string
	lastSynthSSML   bool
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
			// Mirror the SHAPE of classic espeak's real catalogue: internal voice
			// names distinct from wire language codes (the Phase-4 lesson). en →
			// "default", ru → "russian" are the REAL classic espeak names (verified
			// on Debian 13), DISTINCT from espeak-ng's "en"/"Russian".
			{Name: "default", Language: "en", Gender: "male"},
			{Name: "en-us", Language: "en-us", Gender: "male"},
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

func (b *stubBackend) terminate() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.initialized = false
	return nil
}

func (b *stubBackend) version() string { return "espeak stub 1.48.15" }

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
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.voiceErr != nil {
		return b.voiceErr
	}
	if name == "" {
		return nil
	}
	for _, v := range b.voices {
		// Accept BOTH the engine-internal voice id ("default", "russian") AND
		// the wire language code ("en", "ru"). On the real backend
		// espeak_SetVoiceByName accepts BCP-47 codes directly (libespeak 1.48
		// on Debian 13, verified 2026-06: `-v ru` and `-v en` both resolve).
		// The stub mirrors that so the resolveVoice path (which prefers lang
		// over display name after Fix #1 in eadd39b — ported from the
		// espeak-ng sibling) does not synthesise no-ops in stub-backed tests.
		// Matches the espeak-ng stub's setVoice contract verbatim.
		if v.Name == name || apitypes.NormalizeLanguageTag(v.Language) == apitypes.NormalizeLanguageTag(name) {
			return nil
		}
	}
	return fmt.Errorf("%w: %s", ErrVoiceNotFound, name)
}

func (b *stubBackend) setParams(p nativeParams) error {
	b.setParamCalls.Add(1)
	b.mu.Lock()
	b.lastParams = p
	b.mu.Unlock()
	return nil
}

func (b *stubBackend) setRange(mode int) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.setRangeErr != nil {
		return b.setRangeErr
	}
	b.lastRange = mode
	return nil
}

func (b *stubBackend) setVoiceByType(lang, voiceType string) error {
	if _, _, _, ok := mapVoiceType(voiceType); !ok {
		return fmt.Errorf("%w: type %s", ErrVoiceNotFound, voiceType)
	}
	b.mu.Lock()
	b.lastVoiceType = voiceType
	b.lastVoiceLang = lang
	b.mu.Unlock()
	return nil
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

func (b *stubBackend) synth(text string, ssml bool) (synthHandle, error) {
	b.synthCalls.Add(1)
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
	b.mu.Unlock()

	// Producer goroutine — simulates classic espeak's worker thread. Owner:
	// stubBackend. Stop: all chunks emitted + eos set, OR h.cancel() flips the
	// flag. Observation point: the for-loop. The deterministic PCM is a low sine
	// so a manual run is audible; tests only check shape/length.
	go b.producer(h, total, chunks, interval, done, statusErr)
	return h, nil
}

func (b *stubBackend) producer(h *stubHandle, totalBytes, chunks int, interval time.Duration, doneCh chan<- struct{}, statusErr error) {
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
		buf, next := sineS16(phase, emit)
		phase = next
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
// at stubSampleRate, continuing from phase samples. Returns the buffer + the next
// phase. Deterministic.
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
func (b *stubBackend) lastModes() (punctuation, capitals, rng int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lastPunctuation, b.lastCapitals, b.lastRange
}

func (b *stubBackend) lastNativeParams() nativeParams {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lastParams
}

func (b *stubBackend) lastVoiceTypeSel() (lang, voiceType string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lastVoiceLang, b.lastVoiceType
}

func (b *stubBackend) lastSynth() (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lastSynthText, b.lastSynthSSML
}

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
