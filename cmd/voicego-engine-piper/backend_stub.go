//go:build !piper_real

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"
)

// The default-build stub for the piper plugin. Pure Go, no sherpa-onnx
// dependency, builds on CI hosts without libsherpa-onnx-c-api.so. The stub
// satisfies the same backend interface the real backend implements (open →
// handle → generate → close) so the entire engine (serializer, LRU,
// validation, INDEX MARK absence, param mapping, ctx-cancel-via-callback) runs
// in CI under the stub.
//
// CRUCIAL for the 4-engine Variant-C path: the stub reports 16000 Hz per
// handle (matching the research voice vits-piper-en_US-amy-low — see
// /tmp/sherpapiper) so the heterogeneous-rate dispatcher/sink path sees the
// piper plugin streaming a THIRD distinct rate alongside espeak-ng's 22050 and
// rhvoice's 24000. Tests can override via setReportedRate to assert the
// per-chunk rate stamp follows the loaded handle, not a hardcoded constant.

const stubSampleRate = 16000

func init() {
	defaultBackendCtor = func(logger *slog.Logger) backend {
		return newStubBackend(logger)
	}
}

type stubBackend struct {
	logger *slog.Logger

	mu sync.Mutex
	// openErr is the failure injected by tests at the next open() call (then
	// auto-cleared so subsequent opens succeed).
	openErr error
	// reportedRate is the rate the next-opened handle will report. Defaults to
	// stubSampleRate; setReportedRate overrides for the per-chunk-rate test.
	reportedRate uint32
	// segments is the number of segments the next-opened handle will emit per
	// generate() (one per emit() call). Defaults to 1 — short utterance = one
	// callback (the research-observed sherpa shape with MaxNumSentences=1).
	// Tests override (e.g. multi-sentence path asserts ≥2).
	segments int
	// samplesPerSegment shapes the synthetic audio payload size.
	samplesPerSegment int

	// openCalls / generateCalls / closeCalls give tests visibility into LRU
	// behaviour.
	openCalls     atomic.Uint64
	generateCalls atomic.Uint64
	closeCalls    atomic.Uint64

	// lastGenText is the most recent text the engine passed to a handle's
	// generate() — captured under mu so sanitizer round-trip tests can assert
	// the scrubbed bytes reached the backend.
	lastGenText string

	// lastSpec records the last openSpec passed to open() (test hook — asserts
	// the engine resolves the right bundle / NumThreads / etc.).
	lastSpecMu sync.Mutex
	lastSpec   openSpec
}

func newStubBackend(logger *slog.Logger) *stubBackend {
	if logger == nil {
		logger = slog.Default()
	}
	return &stubBackend{
		logger:            logger,
		reportedRate:      stubSampleRate,
		segments:          1,
		samplesPerSegment: stubSampleRate / 10, // 100 ms per segment
	}
}

func (b *stubBackend) version() string { return "stub-piper 1.13.2" }

func (b *stubBackend) open(spec openSpec) (handle, error) {
	b.openCalls.Add(1)
	b.lastSpecMu.Lock()
	b.lastSpec = spec
	b.lastSpecMu.Unlock()

	b.mu.Lock()
	if b.openErr != nil {
		err := b.openErr
		b.openErr = nil
		b.mu.Unlock()
		return nil, fmt.Errorf("%w: %w (voice=%s model=%s)", ErrModelLoad, err, spec.VoiceName, spec.ModelPath)
	}
	rate := b.reportedRate
	segs := b.segments
	sps := b.samplesPerSegment
	b.mu.Unlock()

	if b.logger != nil {
		b.logger.Debug("piper stub: open",
			"voice", spec.VoiceName, "model", spec.ModelPath,
			"num_threads", spec.NumThreads, "max_num_sentences", spec.MaxNumSentences,
			"sample_rate", rate)
	}
	return &stubHandle{
		voice:             spec.VoiceName,
		rate:              rate,
		segments:          segs,
		samplesPerSegment: sps,
		closeFn:           func() { b.closeCalls.Add(1) },
		genFn:             func(text string) { b.generateCalls.Add(1); b.lastGenTextStore(text) },
	}, nil
}

// lastGenTextStore captures the most recent text the engine passed to a
// handle's generate(). Used by sanitizer round-trip tests to assert the
// scrubbed bytes reached the backend.
func (b *stubBackend) lastGenTextStore(text string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lastGenText = text
}

// lastGenTextGet returns the most recent text captured by lastGenTextStore.
func (b *stubBackend) lastGenTextGet() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lastGenText
}

// setOpenErr arms the next open() to fail with err (then auto-clear).
func (b *stubBackend) setOpenErr(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.openErr = err
}

// setReportedRate overrides the per-handle reported rate for subsequent opens.
func (b *stubBackend) setReportedRate(rate uint32) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reportedRate = rate
}

// setSegments overrides the number of emit() calls per generate() — test hook
// for the per-sentence streaming model-limit (the multi-sentence path asserts
// ≥2 segments via this knob; the stub does not actually split text).
func (b *stubBackend) setSegments(n, samplesPerSegment int) {
	if n <= 0 {
		n = 1
	}
	if samplesPerSegment <= 0 {
		samplesPerSegment = 1
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.segments = n
	b.samplesPerSegment = samplesPerSegment
}

func (b *stubBackend) getLastSpec() openSpec {
	b.lastSpecMu.Lock()
	defer b.lastSpecMu.Unlock()
	return b.lastSpec
}

// stubHandle is the stub's per-voice handle. It emits N segments of a low
// 220 Hz sine via the engine's emit closure, honouring ctx-cancel via the
// closure's bool return (false stops at the next segment boundary — the same
// cancel shape sherpa supports).
type stubHandle struct {
	voice             string
	rate              uint32
	segments          int
	samplesPerSegment int

	mu       sync.Mutex
	closed   bool
	lastText string // captured for sanitizer round-trip tests

	closeFn func()
	genFn   func(text string)
}

func (h *stubHandle) sampleRate() uint32 { return h.rate }
func (h *stubHandle) voiceName() string  { return h.voice }

func (h *stubHandle) close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	if h.closeFn != nil {
		h.closeFn()
	}
}

func (h *stubHandle) generate(ctx context.Context, text string, speed float32, emit func([]float32) bool) error {
	h.mu.Lock()
	closed := h.closed
	h.lastText = text
	h.mu.Unlock()
	if closed {
		return errors.New("piper stub: generate on closed handle")
	}
	if h.genFn != nil {
		h.genFn(text)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_ = speed

	buf := make([]float32, h.samplesPerSegment)
	phase := 0.0
	step := 2 * math.Pi * 220.0 / float64(h.rate)
	for s := 0; s < h.segments; s++ {
		for i := range buf {
			buf[i] = float32(math.Sin(phase) * 0.1)
			phase += step
		}
		if !emit(buf) {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return nil
}
