//go:build !piper_streaming_real

package main

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"
)

// Stub backend for default builds/tests. Pure Go, no native libraries. It
// produces deterministic synthetic audio and exercises the same open /
// streaming-generate / cancel / close contract as the real backend.

const stubSampleRate uint32 = 22050

func init() {
	defaultBackendCtor = func(logger *slog.Logger) backend { return newStubBackend(logger) }
}

type stubBackend struct {
	logger *slog.Logger

	mu           sync.Mutex
	openErr      error
	reportedRate uint32
	chunkSamples int
	totalSamples int // test override; <=0 derives from text length

	openCalls     atomic.Uint64
	generateCalls atomic.Uint64
	closeCalls    atomic.Uint64

	lastSpecMu sync.Mutex
	lastSpec   openSpec

	textMu    sync.Mutex
	lastText  string
	lastSpeed float32
}

func newStubBackend(logger *slog.Logger) *stubBackend {
	if logger == nil {
		logger = slog.Default()
	}
	return &stubBackend{
		logger:       logger,
		reportedRate: stubSampleRate,
		chunkSamples: 512,
	}
}

func (b *stubBackend) version() string { return "stub-piper-streaming 1.0.0" }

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
		return nil, fmt.Errorf("%w: %w (voice=%s)", ErrModelLoad, err, spec.VoiceName)
	}
	rate := b.reportedRate
	if spec.SampleRate() > 0 {
		rate = spec.SampleRate()
	}
	chunk := b.chunkSamples
	total := b.totalSamples
	b.mu.Unlock()
	if chunk <= 0 {
		chunk = 512
	}
	return &stubHandle{
		b:      b,
		voice:  spec.VoiceName,
		rate:   rate,
		chunk:  chunk,
		total:  total,
		closeF: func() { b.closeCalls.Add(1) },
	}, nil
}

// SampleRate helper on openSpec returns the sidecar sample rate if present;
// allows tests to override the advertised rate via the stub's reportedRate
// only when no sidecar is supplied.
func (s openSpec) SampleRate() uint32 {
	if s.Sidecar != nil && s.Sidecar.Audio.SampleRate > 0 {
		return uint32(s.Sidecar.Audio.SampleRate)
	}
	return 0
}

func (b *stubBackend) setOpenErr(err error) {
	b.mu.Lock()
	b.openErr = err
	b.mu.Unlock()
}

func (b *stubBackend) setChunkSamples(n int) {
	b.mu.Lock()
	b.chunkSamples = n
	b.mu.Unlock()
}

func (b *stubBackend) setTotalSamples(n int) {
	b.mu.Lock()
	b.totalSamples = n
	b.mu.Unlock()
}

func (b *stubBackend) getLastSpec() openSpec {
	b.lastSpecMu.Lock()
	defer b.lastSpecMu.Unlock()
	return b.lastSpec
}

func (b *stubBackend) getLastText() (string, float32) {
	b.textMu.Lock()
	defer b.textMu.Unlock()
	return b.lastText, b.lastSpeed
}

type stubHandle struct {
	b      *stubBackend
	voice  string
	rate   uint32
	chunk  int
	total  int
	closed atomic.Bool
	closeF func()
}

func (h *stubHandle) sampleRate() uint32 { return h.rate }
func (h *stubHandle) voiceName() string  { return h.voice }

func (h *stubHandle) generate(ctx context.Context, text string, speed float32, emit func([]float32) bool) error {
	h.b.generateCalls.Add(1)
	h.b.textMu.Lock()
	h.b.lastText = text
	h.b.lastSpeed = speed
	h.b.textMu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}
	total := h.total
	if total <= 0 {
		total = len([]rune(text))*256 + 1024
	}
	if total < 1 {
		total = 1
	}
	freq := 220.0
	pos := 0
	for pos < total {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := h.chunk
		if n <= 0 {
			n = 1
		}
		if pos+n > total {
			n = total - pos
		}
		buf := make([]float32, n)
		for i := 0; i < n; i++ {
			buf[i] = float32(0.25 * math.Sin(2*math.Pi*freq*float64(pos+i)/float64(h.rate)))
		}
		if !emit(buf) {
			if err := ctx.Err(); err != nil {
				return err
			}
			return context.Canceled
		}
		pos += n
	}
	return nil
}

func (h *stubHandle) close() {
	if h.closed.CompareAndSwap(false, true) {
		if h.closeF != nil {
			h.closeF()
		}
	}
}
