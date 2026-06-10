//go:build piper_real

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"

	sherpa "github.com/k2-fsa/sherpa-onnx-go-linux"
)

// Real sherpa-onnx-go-linux backend, selected by the piper_real build tag. It
// is the ONLY file in this plugin that imports sherpa-onnx-go-linux, so the
// default build links zero sherpa / onnxruntime / libsherpa-onnx-c-api.so
// symbols. sherpa-onnx-go-linux's build_linux_amd64.go sets the cgo LDFLAGS +
// an rpath into the module's bundled lib dir, so no system install is needed.
//
// CGO justification: sherpa-onnx is the only Go-callable runtime for Piper /
// VITS models; there is no pure-Go reimplementation. OfflineTts +
// GenerateWithCallback is the API surface (one C → Go callback per inferred
// sentence). CGO lives ONLY in this file.
//
// The engine layer above (engine.go) serialises generate() calls per process
// (Reentrant=false advertised) and serialises generate() per handle implicitly
// via the per-engine serializer goroutine. So this backend takes no internal
// lock around generate(); close() does take a defensive lock against a racing
// generate() (e.g. shutdown during in-flight synth on a soon-to-be-evicted
// handle).

func init() {
	defaultBackendCtor = func(logger *slog.Logger) backend {
		if logger == nil {
			logger = slog.Default()
		}
		return &realBackend{logger: logger}
	}
}

type realBackend struct {
	logger *slog.Logger
}

func (b *realBackend) version() string { return sherpa.GetVersion() }

func (b *realBackend) open(spec openSpec) (handle, error) {
	if spec.NumThreads < 1 {
		spec.NumThreads = 1
	}
	if spec.Provider == "" {
		spec.Provider = "cpu"
	}
	for _, p := range []string{spec.ModelPath, spec.TokensPath, spec.DataDir} {
		if _, err := os.Stat(p); err != nil {
			return nil, fmt.Errorf("%w: %q: %w", ErrModelLoad, p, err)
		}
	}

	var c sherpa.OfflineTtsConfig
	c.MaxNumSentences = spec.MaxNumSentences
	c.Model.NumThreads = spec.NumThreads
	c.Model.Provider = spec.Provider
	c.Model.Vits.Model = spec.ModelPath
	c.Model.Vits.Tokens = spec.TokensPath
	c.Model.Vits.DataDir = spec.DataDir
	c.Model.Vits.NoiseScale = 0.667
	c.Model.Vits.NoiseScaleW = 0.8
	c.Model.Vits.LengthScale = 1.0

	tts := sherpa.NewOfflineTts(&c)
	if tts == nil {
		return nil, fmt.Errorf("%w: NewOfflineTts returned nil (voice=%s model=%s)",
			ErrModelLoad, spec.VoiceName, spec.ModelPath)
	}
	rate := tts.SampleRate()
	if rate <= 0 {
		sherpa.DeleteOfflineTts(tts)
		return nil, fmt.Errorf("%w: voice=%s reported non-positive sample rate %d",
			ErrModelLoad, spec.VoiceName, rate)
	}
	if b.logger != nil {
		b.logger.Info("piper real: opened",
			"voice", spec.VoiceName, "model", spec.ModelPath,
			"sample_rate", rate, "num_threads", spec.NumThreads,
			"max_num_sentences", spec.MaxNumSentences, "provider", spec.Provider)
	}
	return &realHandle{
		voice:  spec.VoiceName,
		tts:    tts,
		rate:   uint32(rate),
		logger: b.logger,
	}, nil
}

type realHandle struct {
	voice  string
	rate   uint32
	logger *slog.Logger

	mu     sync.Mutex
	tts    *sherpa.OfflineTts
	closed bool
}

func (h *realHandle) sampleRate() uint32 { return h.rate }
func (h *realHandle) voiceName() string  { return h.voice }

func (h *realHandle) close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	if h.tts != nil {
		sherpa.DeleteOfflineTts(h.tts)
		h.tts = nil
	}
}

// generate runs OfflineTts.GenerateWithCallback. The Go binding fires the
// callback per audio segment with normalised float32 samples in [-1, 1] (one
// sentence per callback under MaxNumSentences=1). The callback's bool return
// continues / aborts at the next segment boundary. We forward each segment to
// emit and translate emit's bool straight to sherpa's return, so a ctx-cancel
// observation inside the engine's emit closure unwinds promptly.
//
// GenerateWithCallback ALSO returns the full GeneratedAudio at the end (the
// binding copies samples a second time). We discard it — the per-segment stream
// is the data path. A nil return with no ctx cancel signals synth failure.
func (h *realHandle) generate(ctx context.Context, text string, speed float32, emit func([]float32) bool) error {
	h.mu.Lock()
	if h.closed || h.tts == nil {
		h.mu.Unlock()
		return errors.New("piper real: generate on closed handle")
	}
	tts := h.tts
	h.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}
	if speed <= 0 {
		speed = 1.0
	}
	audio := tts.GenerateWithCallback(text, 0, speed, func(samples []float32) bool {
		return emit(samples)
	})
	if audio == nil && ctx.Err() == nil {
		return fmt.Errorf("%w: GenerateWithCallback returned nil (voice=%s text=%q)",
			ErrPiperSynth, h.voice, truncForLog(text))
	}
	return nil
}

// truncForLog clips a string for safe logging (a paragraph in the error path
// is noise).
func truncForLog(s string) string {
	const max = 80
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
