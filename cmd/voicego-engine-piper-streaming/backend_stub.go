//go:build !piper_streaming_real

package main

import (
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"

	enginev1 "voicego/pkg/api/engine/v1"
	enginesdk "voicego/pkg/sdk/engine"
)

// Stub backend for default builds/tests. Pure Go, no native libraries. It
// produces deterministic synthetic audio and exercises the same
// init/synthesize/cancel/shutdown contract as the native wrapper backend.

const stubSampleRate uint32 = 22050

func init() {
	defaultBackendCtor = func(cfg *parsedConfig, logger *slog.Logger) backend {
		return newStubBackend(cfg, logger)
	}
}

type stubBackend struct {
	cfg    *parsedConfig
	logger *slog.Logger

	mu         sync.Mutex
	cat        *catalog
	dir        string
	rate       uint32
	chunk      int
	total      int
	synthErr   error
	closed     bool
	lastReq    *enginev1.SynthRequest
	lastReqMu  sync.Mutex
	initCalls  atomic.Uint64
	synthCalls atomic.Uint64
	closeCalls atomic.Uint64
}

func newStubBackend(cfg *parsedConfig, logger *slog.Logger) *stubBackend {
	if logger == nil {
		logger = slog.Default()
	}
	return &stubBackend{
		cfg:    cfg,
		logger: logger,
		rate:   stubSampleRate,
		chunk:  512,
	}
}

func (b *stubBackend) init() error {
	b.initCalls.Add(1)
	if b.cfg == nil {
		return fmt.Errorf("%w: nil config", ErrPluginInit)
	}
	dir := resolveModelsPath(b.cfg.modelsPath)
	if dir == "" {
		if b.cfg.modelsPath != "" {
			return fmt.Errorf("%w: configured models_path %q does not exist or is not a directory",
				ErrPluginInit, b.cfg.modelsPath)
		}
		return fmt.Errorf("%w: models_path not set and no candidate exists (tried: %v)",
			ErrPluginInit, modelsPathCandidates)
	}
	bundles, err := scanModelsPath(dir, b.logger)
	if err != nil {
		return err
	}
	if len(bundles) == 0 {
		return fmt.Errorf("%w: no usable split streaming bundles under %q (need encoder.onnx, decoder.onnx, tokens.txt, one *.onnx.json, split.json, espeak-ng-data/)",
			ErrPluginInit, dir)
	}
	b.mu.Lock()
	b.dir = dir
	b.cat = newCatalog(bundles)
	b.mu.Unlock()
	b.logger.Debug("piper-streaming: stub backend ready",
		"models_path", dir, "bundles", len(bundles),
		"load", b.cfg.load, "preload_default", b.cfg.preloadDefault,
		"preload_voices", len(b.cfg.preloadVoices))
	return nil
}

func (b *stubBackend) version() string { return "stub-piper-streaming 1.1.0" }

func (b *stubBackend) modelsDir() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.dir
}

func (b *stubBackend) catalog() *catalog {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.cat
}

func (b *stubBackend) set(fn func(*stubBackend)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	fn(b)
}

func (b *stubBackend) getLastRequest() *enginev1.SynthRequest {
	b.lastReqMu.Lock()
	defer b.lastReqMu.Unlock()
	return b.lastReq
}

func (b *stubBackend) resolveVoice(req *enginev1.SynthRequest) string {
	cat := b.catalog()
	if req.GetVoice() != "" {
		return req.GetVoice()
	}
	if lang := req.GetLanguage(); lang != "" {
		if vs := cat.listVoices(lang); len(vs) > 0 {
			return vs[0].GetName()
		}
	}
	if b.cfg != nil && b.cfg.defaultVoice != "" {
		return b.cfg.defaultVoice
	}
	if all := cat.listVoices(""); len(all) > 0 {
		return all[0].GetName()
	}
	return ""
}

func (b *stubBackend) synthesize(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink, tr *traceCtx) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if sink == nil {
		return fmt.Errorf("%w: nil PCM sink", ErrSynth)
	}
	if req == nil {
		req = &enginev1.SynthRequest{}
	}
	b.synthCalls.Add(1)
	b.lastReqMu.Lock()
	b.lastReq = req
	b.lastReqMu.Unlock()

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return ErrClosed
	}
	cat := b.cat
	rate := b.rate
	chunk := b.chunk
	total := b.total
	err := b.synthErr
	dir := b.dir
	b.mu.Unlock()

	if err != nil {
		return err
	}
	voice := b.resolveVoice(req)
	if voice == "" || cat == nil || !cat.hasVoice(voice) {
		return fmt.Errorf("%w: model not found: %s", ErrModelNotFound, voice)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	text := req.GetText()
	tr.stage(b.logger, "generate_start")
	if total <= 0 {
		total = len([]rune(text))*256 + 1024
	}
	if total < 1 {
		total = 1
	}
	if chunk <= 0 {
		chunk = 512
	}
	np := mapParams(req.GetRate(), req.GetPitch(), req.GetVolume())
	freq := 220.0
	pos := 0
	firstPCM := false
	firstWrite := false
	for pos < total {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := chunk
		if pos+n > total {
			n = total - pos
		}
		buf := make([]byte, n*2)
		for i := 0; i < n; i++ {
			v := math.Sin(2*math.Pi*freq*float64(pos+i)/float64(rate)) * 0.25 * float64(np.Gain)
			if v > 1 {
				v = 1
			} else if v < -1 {
				v = -1
			}
			binary.LittleEndian.PutUint16(buf[2*i:], uint16(int16(v*32767)))
		}
		if !firstPCM {
			firstPCM = true
			tr.stageBytes(b.logger, "first_pcm_callback", len(buf))
		}
		if err := sink.WritePCM(buf, rate, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
			return err
		}
		if !firstWrite {
			firstWrite = true
			tr.stageBytes(b.logger, "first_write_pcm", len(buf))
		}
		pos += n
	}
	_ = dir
	return nil
}

func (b *stubBackend) shutdown(context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closeCalls.Add(1)
	b.closed = true
	return nil
}
