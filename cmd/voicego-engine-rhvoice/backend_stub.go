//go:build !rhvoice_real

package main

import (
	"encoding/binary"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"
	"time"
)

// defaultBackend selects the stub at build time. The rhvoice_real build uses the
// static libRHVoice_tts C ABI bridge instead (native.go, engine_native.go).
func defaultBackend(logger *slog.Logger) backend {
	return newStubBackend(logger)
}

// stubSampleRate is the native rate the stub claims, matching RHVoice's real
// 24000 Hz. CRUCIAL for 4.8: the stub emits at 24000 (NOT espeak-ng's 22050) so
// CI exercises the heterogeneous-rate Variant C path — both plugins, two rates,
// one sink — WITHOUT librhvoice. It is reported via synthHandle.sampleRate, the
// same path the real backend uses for the RHVoice set_sample_rate callback.
const stubSampleRate = 24000

// stubBackend is a pure-Go fake RHVoice backend for the default build (no
// rhvoice_real tag) so the binary builds + tests in CI WITHOUT librhvoice. It
// emits a low-amplitude sine at stubSampleRate (audible-but-quiet so a manual run
// produces a tone, not silence) and mirrors librhvoice's threading +
// backpressure contract:
//
//   - synth() returns a per-request handle fed by a "producer" goroutine
//     simulating RHVoice's synth call.
//   - The producer writes deterministic PCM in batches, applying backpressure
//     (blocks while the buffer is full) — the stub mirror of RHVoice's
//     play_speech blocking in voicego_rh_write_blocking.
//   - It reports the sample rate up front (the set_sample_rate-callback mirror).
//   - It queues INDEX MARK events at the start of synth so default-build tests
//     exercise the mark plumbing.
//   - synchronize() blocks until the producer set eos or was cancelled.
//   - cancel() flips a flag + pokes the producer.
type stubBackend struct {
	logger *slog.Logger

	mu          sync.Mutex
	initialized bool
	voices      []voiceInfo

	// reportedRate is the rate the stub reports via the set_sample_rate-callback
	// mirror. Defaults to stubSampleRate; a test may override it to exercise the
	// per-chunk rate path with a non-default rate.
	reportedRate uint32

	// bytesPerSynth / chunks / chunkInterval shape the producer's emit pattern.
	bytesPerSynth int
	chunks        int
	chunkInterval time.Duration

	// marks queued at the start of each synth (INDEX MARK simulation). Tests set
	// it via setMarks.
	marks []markEvent

	// synthErr injected for the error path (tests).
	synthErr error

	active     *stubHandle
	activeDone chan struct{}

	// call counters for tests/diagnostics.
	synthCalls  atomic.Uint64
	cancelCalls atomic.Uint64

	// lastReq records the last synthRequest passed to synth (tests assert the
	// voice + native params actually reached the backend).
	lastReqMu sync.Mutex
	lastReq   synthRequest
}

func newStubBackend(logger *slog.Logger) *stubBackend {
	if logger == nil {
		logger = slog.Default()
	}
	return &stubBackend{
		logger:        logger,
		reportedRate:  stubSampleRate,
		bytesPerSynth: 6 * 1024, // ~128 ms @ 24000 mono S16LE
		chunks:        4,
		chunkInterval: 1 * time.Millisecond,
		// Mirror the SHAPE of RHVoice's real catalogue: profile names distinct
		// from wire language codes, Russian + English voices, with country codes.
		voices: []voiceInfo{
			{Name: "Aleksandr", Language: "ru", Country: "RU", Gender: "male"},
			{Name: "Anna", Language: "ru", Country: "RU", Gender: "female"},
			{Name: "Elena", Language: "ru", Country: "RU", Gender: "female"},
			{Name: "Irina", Language: "ru", Country: "RU", Gender: "female"},
			{Name: "Alan", Language: "en", Country: "GB", Gender: "male"},
			{Name: "BDL", Language: "en", Country: "US", Gender: "male"},
			{Name: "CLB", Language: "en", Country: "US", Gender: "female"},
			{Name: "SLT", Language: "en", Country: "US", Gender: "female"},
		},
	}
}

func (b *stubBackend) init(dataPath string) error {
	_ = dataPath
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.initialized {
		return fmt.Errorf("%w: init called twice", ErrRHVoiceInit)
	}
	b.initialized = true
	return nil
}

func (b *stubBackend) terminate() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.initialized = false
	return nil
}

func (b *stubBackend) version() string { return "RHVoice stub 1.8.0" }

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

func (b *stubBackend) synth(req synthRequest) (synthHandle, error) {
	b.synthCalls.Add(1)
	b.lastReqMu.Lock()
	b.lastReq = req
	b.lastReqMu.Unlock()

	b.mu.Lock()
	if b.synthErr != nil {
		err := b.synthErr
		b.mu.Unlock()
		return nil, err
	}
	// Validate the voice against the catalogue (the real backend cannot synth an
	// unknown profile; RHVoice_new_message returns NULL). "" = RHVoice default.
	if req.Voice != "" {
		known := false
		for _, v := range b.voices {
			if v.Name == req.Voice {
				known = true
				break
			}
		}
		if !known {
			b.mu.Unlock()
			return nil, fmt.Errorf("%w: %s", ErrVoiceNotFound, req.Voice)
		}
	}
	h := newStubHandle(defaultRingbufferCap, b.reportedRate)
	h.marks = append(h.marks, b.marks...)
	b.active = h
	b.activeDone = make(chan struct{})
	total := b.bytesPerSynth
	if total <= 0 {
		total = 1
	}
	chunks := b.chunks
	if chunks <= 0 {
		chunks = 1
	}
	interval := b.chunkInterval
	rate := b.reportedRate
	done := b.activeDone
	b.mu.Unlock()

	// Producer goroutine — simulates RHVoice's synth call. Owner: stubBackend.
	// Stop: all chunks emitted + eos set, OR h.cancel() flips the flag.
	// Observation point: the for-loop. The deterministic PCM is a low sine so a
	// manual run is audible; tests only check shape/length.
	go b.producer(h, total, chunks, interval, rate, done)
	return h, nil
}

func (b *stubBackend) producer(h *stubHandle, totalBytes, chunks int, interval time.Duration, rate uint32, doneCh chan<- struct{}) {
	defer close(doneCh)
	defer h.markEOS()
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
		buf, next := sineS16(phase, emit, rate)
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
// at the given rate, continuing from phase samples. Returns the buffer + the
// next phase. Deterministic.
func sineS16(phase, n int, rate uint32) ([]byte, int) {
	n &^= 1
	samples := n / 2
	const amp = 2000.0 // ~6% of full scale: quiet but audible
	const freq = 440.0
	buf := make([]byte, n)
	for i := 0; i < samples; i++ {
		t := float64(phase+i) / float64(rate)
		v := int16(amp * math.Sin(2*math.Pi*freq*t))
		binary.LittleEndian.PutUint16(buf[i*2:], uint16(v))
	}
	return buf, phase + samples
}

func (b *stubBackend) synchronize() error {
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

// setReportedRate overrides the rate the stub reports via the set_sample_rate
// mirror (test hook, to exercise the per-chunk rate path with a non-24000 rate).
func (b *stubBackend) setReportedRate(rate uint32) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reportedRate = rate
}

// lastSynthRequest returns the most recent synthRequest (test hook).
func (b *stubBackend) lastSynthRequest() synthRequest {
	b.lastReqMu.Lock()
	defer b.lastReqMu.Unlock()
	return b.lastReq
}

// stubHandle implements synthHandle as a bounded byte queue + eos atomic,
// modelling the C SPSC ringbuffer's BACKPRESSURE: push() (producer) blocks while
// full until read() (consumer) frees space, OR cancel fires. It carries a small
// mark queue mirroring the C bounded mark queue, and the RHVoice-reported sample
// rate (the set_sample_rate-callback mirror).
type stubHandle struct {
	mu         sync.Mutex
	notFull    *sync.Cond
	buf        []byte
	cap        int
	rate       uint32
	eosFlag    atomic.Bool
	cancelFlag atomic.Bool
	cancelCh   chan struct{}
	droppedCnt atomic.Uint64
	marks      []markEvent
}

func newStubHandle(capBytes int, rate uint32) *stubHandle {
	if capBytes <= 0 {
		capBytes = defaultRingbufferCap
	}
	h := &stubHandle{
		buf:      make([]byte, 0, capBytes),
		cap:      capBytes,
		rate:     rate,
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

func (h *stubHandle) sampleRate() uint32 { return h.rate }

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

func (h *stubHandle) cancel() {
	if h.cancelFlag.CompareAndSwap(false, true) {
		close(h.cancelCh)
		h.mu.Lock()
		h.notFull.Broadcast()
		h.mu.Unlock()
	}
}

func (h *stubHandle) isCancelled() bool { return h.cancelFlag.Load() }
